package llm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAgentCLI puts an executable named bin on an otherwise empty PATH.
// The script records its arguments and SHMEM_INCOGNITO to files under the
// returned directory, then runs body.
func fakeAgentCLI(t *testing.T, bin, body string) string {
	t.Helper()
	t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "")
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		`printf '%s\n' "$@" > "` + dir + `/args"` + "\n" +
		`printf '%s' "${SHMEM_INCOGNITO:-}" > "` + dir + `/incognito"` + "\n" +
		body + "\n"
	if err := os.WriteFile(filepath.Join(dir, bin), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return dir
}

// The Codex marker is a hint: with it set, the CLI still runs, and an
// answer comes back when the network turns out to work.
func TestAgentCLI_NetworkMarkerStillTriesTheCall(t *testing.T) {
	for _, provider := range []string{ProviderCodexCLI, ProviderClaudeCLI} {
		t.Run(provider, func(t *testing.T) {
			dir := fakeAgentCLI(t, AgentCLIBinary(provider), `
cat > /dev/null
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; fi
  shift
done
if [ -n "$out" ]; then echo "answer" > "$out"; else echo "answer"; fi`)
			t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "1")
			l, err := NewAgentCLILLM(provider, "")
			if err != nil {
				t.Fatal(err)
			}
			if got, err := l.Generate("prompt"); err != nil || got != "answer" {
				t.Fatalf("allowlisted sandbox: got %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "args")); err != nil {
				t.Errorf("agent CLI was not run: %v", err)
			}
		})
	}
}

// When the marked sandbox's call fails like a cut-off network, the error
// says why and how to get answers; other failures keep the CLI's own
// message.
func TestAgentCLI_NetworkMarkerExplainsNetworkFailures(t *testing.T) {
	for _, provider := range []string{ProviderCodexCLI, ProviderClaudeCLI} {
		t.Run(provider, func(t *testing.T) {
			fakeAgentCLI(t, AgentCLIBinary(provider), `cat > /dev/null; echo "error sending request: dns error: failed to lookup address" >&2; exit 1`)
			t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "1")
			l, err := NewAgentCLILLM(provider, "")
			if err != nil {
				t.Fatal(err)
			}
			_, err = l.Generate("prompt")
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range []string{provider, "CODEX_SANDBOX_NETWORK_DISABLED=1", "failed to lookup address", "regular terminal", "API key", "network access"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error missing %q: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), "\n") {
				t.Errorf("error should be one line, for MCP callers and hook stderr: %q", err)
			}
		})
	}

	fakeAgentCLI(t, "claude", `cat > /dev/null; echo "Invalid API key · Please run /login" >&2; exit 1`)
	t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "1")
	l, err := NewAgentCLILLM(ProviderClaudeCLI, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.Generate("prompt")
	if err == nil || !strings.Contains(err.Error(), "/login") || strings.Contains(err.Error(), "CODEX_SANDBOX_NETWORK_DISABLED") {
		t.Errorf("a sign-in failure should keep the CLI's message, not blame the sandbox; got %v", err)
	}
}

func TestAgentCLI_SessionMarkersDoNotImplyNetworkDisabled(t *testing.T) {
	for _, marker := range []string{"", "0"} {
		t.Run("network-disabled="+marker, func(t *testing.T) {
			fakeAgentCLI(t, "claude", `cat > /dev/null; echo "answer"`)
			t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", marker)
			t.Setenv("CLAUDECODE", "1")
			t.Setenv("CODEX_THREAD_ID", "test-thread")
			l, err := NewAgentCLILLM(ProviderClaudeCLI, "")
			if err != nil {
				t.Fatal(err)
			}
			if got, err := l.Generate("prompt"); err != nil || got != "answer" {
				t.Fatalf("network-enabled session: got %q, %v", got, err)
			}
		})
	}
}

func TestAgentCLI_ClaudeGenerate(t *testing.T) {
	dir := fakeAgentCLI(t, "claude", `cat > /dev/null; echo "  the answer  "`)

	l, err := NewLLM(ProviderConfig{Provider: ProviderClaudeCLI, Role: RoleQA})
	if err != nil {
		t.Fatalf("NewLLM: %v", err)
	}
	if !l.CanGenerate() {
		t.Fatal("agent CLI providers must generate")
	}
	got, err := l.Generate("what was I working on?")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "the answer" {
		t.Errorf("Generate = %q, want trimmed %q", got, "the answer")
	}

	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"-p", "--setting-sources", "--strict-mcp-config", "--no-session-persistence", "haiku"} {
		if !strings.Contains(string(args), want+"\n") {
			t.Errorf("claude args missing %q; got:\n%s", want, args)
		}
	}
	// The headless session must not be captured back into memory.
	if inc, _ := os.ReadFile(filepath.Join(dir, "incognito")); string(inc) != "1" {
		t.Errorf("SHMEM_INCOGNITO = %q in the agent CLI's env, want 1", inc)
	}
}

func TestAgentCLI_CodexReadsLastMessageFile(t *testing.T) {
	// codex exec writes its final message to the -o file, not stdout.
	dir := fakeAgentCLI(t, "codex", `
cat > /dev/null
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; fi
  shift
done
echo "progress noise on stdout"
echo "codex says hi" > "$out"`)

	l, err := NewAgentCLILLM(ProviderCodexCLI, "")
	if err != nil {
		t.Fatalf("NewAgentCLILLM: %v", err)
	}
	got, err := l.Generate("prompt")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "codex says hi" {
		t.Errorf("Generate = %q, want the -o file's contents", got)
	}
	// No hooks and not shmem's MCP server: the user's config registers it,
	// and it would otherwise start, and recall, inside every answer.
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"features.hooks=false", "mcp_servers.shmem.enabled=false"} {
		if !strings.Contains(string(args), want+"\n") {
			t.Errorf("codex args missing %q; got:\n%s", want, args)
		}
	}
}

func TestAgentCLI_FailureIncludesOutput(t *testing.T) {
	fakeAgentCLI(t, "claude", `cat > /dev/null; echo "Invalid API key · Please run /login" >&2; exit 1`)
	l, err := NewAgentCLILLM(ProviderClaudeCLI, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.Generate("prompt")
	if err == nil || !strings.Contains(err.Error(), "/login") {
		t.Errorf("error should carry the CLI's own message; got %v", err)
	}
}

func TestAgentCLI_MissingBinary(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := NewAgentCLILLM(ProviderClaudeCLI, ""); err == nil {
		t.Error("expected an error when claude is not on PATH")
	}
	if AgentCLISignedIn(ProviderClaudeCLI) {
		t.Error("a missing CLI can't be signed in")
	}
}

func TestAgentCLISignedIn_Claude(t *testing.T) {
	fakeAgentCLI(t, "claude", `echo '{"loggedIn": true, "authMethod": "claude.ai"}'`)
	if !AgentCLISignedIn(ProviderClaudeCLI) {
		t.Error("loggedIn:true should count as signed in")
	}
	fakeAgentCLI(t, "claude", `echo '{"loggedIn": false}'`)
	if AgentCLISignedIn(ProviderClaudeCLI) {
		t.Error("loggedIn:false should not count as signed in")
	}
}

func TestAgentCLISignedIn_Codex(t *testing.T) {
	fakeAgentCLI(t, "codex", `echo "Logged in using ChatGPT"`)
	if !AgentCLISignedIn(ProviderCodexCLI) {
		t.Error("'Logged in' should count as signed in")
	}
	fakeAgentCLI(t, "codex", `echo "Not logged in"; exit 1`)
	if AgentCLISignedIn(ProviderCodexCLI) {
		t.Error("a failing status command should not count as signed in")
	}
}

func TestPickOllamaModel(t *testing.T) {
	cases := []struct {
		models []string
		want   string
	}{
		{nil, ""},
		{[]string{"nomic-embed-text:latest"}, ""},
		{[]string{"nomic-embed-text:latest", "llama3.2:3b"}, "llama3.2:3b"},
		{[]string{"llama3.2:3b", DefaultOllamaModel}, DefaultOllamaModel},
	}
	for _, c := range cases {
		if got := PickOllamaModel(c.models); got != c.want {
			t.Errorf("PickOllamaModel(%v) = %q, want %q", c.models, got, c.want)
		}
	}
}

func TestQAProviderAvailable(t *testing.T) {
	for _, k := range append(append([]string{}, QAProviderChain...),
		"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY", "OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY") {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	if QAProviderAvailable() {
		t.Error("no provider, no key, no Ollama: nothing should be available")
	}
	t.Setenv("SHMEM_QA_PROVIDER", ProviderClaudeCLI)
	if !QAProviderAvailable() {
		t.Error("an explicit provider should count as available")
	}
}

func TestNoQAProviderError(t *testing.T) {
	err := NoQAProviderError("/home/user/.shmem/.env")
	if !errors.Is(err, ErrNoQAProvider) {
		t.Error("NoQAProviderError should unwrap to ErrNoQAProvider")
	}
	if !strings.Contains(err.Error(), "/home/user/.shmem/.env") || !strings.Contains(err.Error(), "next time you ask") {
		t.Errorf("note should name the env file and the fix; got:\n%s", err)
	}
}

// Agent CLIs read instructions from their working directory, so each
// call gets a fresh private one, never a shared directory like /tmp
// where another local user could plant an AGENTS.md (in it or above
// it), and it is removed
// afterward.
func TestAgentCLI_RunsInAPrivateDir(t *testing.T) {
	for _, provider := range []string{ProviderClaudeCLI, ProviderCodexCLI} {
		t.Run(provider, func(t *testing.T) {
			rec := t.TempDir()
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
			fakeAgentCLI(t, AgentCLIBinary(provider), `
cat > /dev/null
pwd > "`+rec+`/cwd"
[ -d .git ] && echo yes > "`+rec+`/git"
ls -ld . | cut -c1-10 > "`+rec+`/mode"
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; fi
  shift
done
if [ -n "$out" ]; then echo ok > "$out"; else echo ok; fi`)
			l, err := NewAgentCLILLM(provider, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.Generate("prompt"); err != nil {
				t.Fatalf("Generate: %v", err)
			}
			cwd, _ := os.ReadFile(filepath.Join(rec, "cwd"))
			wd := strings.TrimSpace(string(cwd))
			if wd == "" || filepath.Clean(wd) == filepath.Clean(os.TempDir()) {
				t.Fatalf("ran in %q, want a fresh directory", wd)
			}
			// An agent reads AGENTS.md from every directory up to the
			// nearest repo: the work dir must sit in the user's own cache,
			// not the shared temp dir, and be a repo root itself.
			if filepath.Clean(filepath.Dir(wd)) == filepath.Clean(os.TempDir()) || !strings.Contains(wd, filepath.Join("shmem", "agent")) {
				t.Errorf("ran in %q, want a dir under the user's cache", wd)
			}
			if g, _ := os.ReadFile(filepath.Join(rec, "git")); strings.TrimSpace(string(g)) != "yes" {
				t.Errorf("work dir has no .git to stop the instruction-file walk")
			}
			if mode, _ := os.ReadFile(filepath.Join(rec, "mode")); strings.TrimSpace(string(mode)) != "drwx------" {
				t.Errorf("working dir mode %q, want drwx------", mode)
			}
			if _, err := os.Stat(wd); !os.IsNotExist(err) {
				t.Errorf("working dir %s left behind: %v", wd, err)
			}
		})
	}
}
