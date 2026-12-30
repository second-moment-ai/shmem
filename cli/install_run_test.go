package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// installSandbox isolates everything `shmem install` reads or writes: the
// shmem root, Claude Code and Codex config dirs, OpenCode's XDG config, and
// HOME (Gemini). PATH holds only binDir, so no real agent CLI or Ollama is
// detected unless a test plants one there.
func installSandbox(t *testing.T) (root, claudeDir, binDir string) {
	t.Helper()
	root = envSandbox(t)
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	claudeDir = filepath.Join(base, "claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CODEX_HOME", filepath.Join(base, "codex"))
	t.Setenv("COPILOT_HOME", filepath.Join(base, "copilot"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg"))
	binDir = filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/usr/bin:/bin")
	for _, k := range []string{"CLAUDECODE", "CODEX_SANDBOX_NETWORK_DISABLED", "SHMEM_LLM_PROVIDER", "SHMEM_PROVIDER",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "MUSE_WORKSPACE", "HATCH_API_SOCKET"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "JARVIS_") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	prevOpt := museOptRoot
	museOptRoot = base
	t.Cleanup(func() { museOptRoot = prevOpt })
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	return root, claudeDir, binDir
}

func TestInstall_AgentCLISandboxWarning(t *testing.T) {
	for _, mode := range []string{"detected", "explicit", "configured", "api-key", "network-enabled"} {
		t.Run(mode, func(t *testing.T) {
			_, _, binDir := installSandbox(t)
			fake := "#!/bin/sh\nif [ \"$1\" = login ]; then echo 'Logged in using ChatGPT'; fi\n"
			if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "1")
			opts := installOpts{noImport: true}
			switch mode {
			case "explicit":
				opts.provider = "codex-cli"
			case "configured":
				t.Setenv("SHMEM_QA_PROVIDER", "codex-cli")
			case "api-key":
				t.Setenv("OPENAI_API_KEY", "test-key")
			case "network-enabled":
				t.Setenv("CODEX_SANDBOX_NETWORK_DISABLED", "0")
				t.Setenv("CODEX_THREAD_ID", "test-thread")
			}
			out := runInstallCaptured(t, opts)
			wantWarning := mode != "api-key" && mode != "network-enabled"
			if got := strings.Contains(out, "CODEX_SANDBOX_NETWORK_DISABLED=1"); got != wantWarning {
				t.Errorf("sandbox warning present = %v, want %v:\n%s", got, wantWarning, out)
			}
			if wantWarning && (!strings.Contains(out, "regular terminal") || !strings.Contains(out, "network access")) {
				t.Errorf("sandbox warning missing remediation:\n%s", out)
			}
			if wantWarning && strings.Contains(out, "No API key found") {
				t.Errorf("the speed note's API-key advice contradicts the sandbox warning:\n%s", out)
			}
		})
	}
}

func runInstallCaptured(t *testing.T, opts installOpts) string {
	t.Helper()
	var err error
	out := captureStdout(t, func() { err = runInstall(opts) })
	if err != nil {
		t.Fatalf("runInstall: %v\n%s", err, out)
	}
	return out
}

func TestInstall_WiresClaudeConfigDirAndExplainsMissingLLM(t *testing.T) {
	root, claudeDir, _ := installSandbox(t)

	out := runInstallCaptured(t, installOpts{})

	for _, want := range []string{
		"memory created at",
		"Claude Code found: installed capture hooks",
		"no past sessions here",
		"no LLM found",
		"shmem login",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("install output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("output to a pipe must not carry color codes:\n%q", out)
	}
	if strings.Contains(out, "Codex found") {
		t.Errorf("Codex has no config dir and no binary here; it shouldn't be wired:\n%s", out)
	}

	settings, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil || !strings.Contains(string(settings), "shmem hook user-message") {
		t.Errorf("hooks not written to $CLAUDE_CONFIG_DIR/settings.json: %v\n%s", err, settings)
	}
	if _, err := os.Stat(filepath.Join(claudeDir, "CLAUDE.md")); err != nil {
		t.Errorf("recall note not written to $CLAUDE_CONFIG_DIR: %v", err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".claude")); err == nil {
		t.Error("install wrote to ~/.claude despite CLAUDE_CONFIG_DIR")
	}
	if env, _ := os.ReadFile(filepath.Join(root, ".env")); strings.Contains(string(env), "SHMEM_QA_PROVIDER") {
		t.Errorf("no provider was found, so none should be recorded:\n%s", env)
	}

	// Re-running is safe and reports the existing store.
	again := runInstallCaptured(t, installOpts{})
	if !strings.Contains(again, "memory at") || strings.Contains(again, "memory created") {
		t.Errorf("second run should find the existing store:\n%s", again)
	}
}

func TestInstall_PicksAPIKey(t *testing.T) {
	root, _, _ := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")

	out := runInstallCaptured(t, installOpts{noImport: true})

	if !strings.Contains(out, "answers via Anthropic (ANTHROPIC_API_KEY)") {
		t.Errorf("expected the key to be picked up:\n%s", out)
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(env), "SHMEM_QA_PROVIDER=anthropic") {
		t.Errorf(".env missing provider:\n%s", env)
	}
	if strings.Contains(string(env), "sk-ant-test") {
		t.Error("install must not copy the key itself into .env")
	}
}

func TestInstall_FallsBackToSignedInClaudeCLI(t *testing.T) {
	root, _, binDir := installSandbox(t)
	fake := "#!/bin/sh\nif [ \"$1\" = auth ]; then echo '{\"loggedIn\": true}'; fi\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})

	if !strings.Contains(out, "answers via your Claude Code sign-in (claude -p)") {
		t.Errorf("expected the signed-in Claude Code CLI to be used:\n%s", out)
	}
	// The user is told, since it spends their plan.
	if !strings.Contains(out, "headlessly") || !strings.Contains(out, "API key") {
		t.Errorf("expected a note about using the agent CLI:\n%s", out)
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(env), "SHMEM_QA_PROVIDER=claude-cli") {
		t.Errorf(".env missing claude-cli provider:\n%s", env)
	}
}

func TestInstall_ForUnknownHost(t *testing.T) {
	installSandbox(t)
	if err := runInstall(installOpts{host: "cursor"}); err == nil || !strings.Contains(err.Error(), "manual wiring") {
		t.Errorf("cursor should point at manual wiring steps; got %v", err)
	}
}

// fakeOllamaTags serves an Ollama tag list with qwen2.5:1.5b pulled and
// points SHMEM_OLLAMA_URL at it.
func fakeOllamaTags(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"name":"qwen2.5:1.5b"}]}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
}

func TestInstall_OllamaAsTheOnlyOptionWarns(t *testing.T) {
	installSandbox(t)
	fakeOllamaTags(t)

	out := runInstallCaptured(t, installOpts{noImport: true})
	for _, want := range []string{"answers via Ollama (qwen2.5:1.5b)", "Local models answer slowly"} {
		if !strings.Contains(out, want) {
			t.Errorf("install output missing %q:\n%s", want, out)
		}
	}
}

func TestInstall_PrefersAgentSignInOverOllama(t *testing.T) {
	_, _, binDir := installSandbox(t)
	fakeOllamaTags(t)
	claude := "#!/bin/sh\n[ \"$1\" = auth ] && echo '{\"loggedIn\":true}'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claude), 0o755); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})
	if !strings.Contains(out, "answers via your Claude Code sign-in") {
		t.Errorf("a signed-in Claude Code should win over Ollama:\n%s", out)
	}
	if strings.Contains(out, "via Ollama") || strings.Contains(out, "Local models") {
		t.Errorf("Ollama shouldn't be picked or mentioned:\n%s", out)
	}
}

func TestInstall_RemoteBeatsOllama(t *testing.T) {
	installSandbox(t)
	fakeOllamaTags(t)
	if err := remotes.Add("origin", "https://127.0.0.1:1/mcp", "tok"); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})
	if !strings.Contains(out, "answers through your remote") {
		t.Errorf("with a remote, ask should go through it, not a local Ollama:\n%s", out)
	}
	if strings.Contains(out, "via Ollama") || strings.Contains(out, "Local models") {
		t.Errorf("Ollama shouldn't be picked or mentioned:\n%s", out)
	}
}

func TestInstall_ExplicitOllamaWarns(t *testing.T) {
	installSandbox(t)

	out := runInstallCaptured(t, installOpts{provider: "ollama", noImport: true})
	if !strings.Contains(out, "Local models answer slowly") {
		t.Errorf("an explicit ollama choice should still get the note:\n%s", out)
	}
}

// Bedrock set up only in Claude Code's settings.json env block, the usual
// place, is found by an install run from a plain terminal.
func TestInstall_FindsBedrockInClaudeSettings(t *testing.T) {
	root, claudeDir, _ := installSandbox(t)
	settings := `{"env":{"CLAUDE_CODE_USE_BEDROCK":"1","AWS_REGION":"us-west-2","AWS_PROFILE":"work"}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})

	if !strings.Contains(out, "answers via Claude on Bedrock") {
		t.Errorf("expected Bedrock from Claude Code's settings:\n%s", out)
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	for _, want := range []string{"SHMEM_QA_PROVIDER=bedrock", "SHMEM_AWS_REGION=us-west-2", "AWS_PROFILE=work"} {
		if !strings.Contains(string(env), want) {
			t.Errorf(".env missing %s:\n%s", want, env)
		}
	}
}

func TestInstall_ExplicitKeyProviderWithoutKey(t *testing.T) {
	installSandbox(t)

	out := runInstallCaptured(t, installOpts{provider: "openai", noImport: true})
	if !strings.Contains(out, "answers via openai once OPENAI_API_KEY is set") || strings.Contains(out, "✓ answers via openai") {
		t.Errorf("a key provider with no key should say what's missing, not succeed:\n%s", out)
	}
}

func TestInstall_RejectsUnknownProvider(t *testing.T) {
	root, _, _ := installSandbox(t)
	cmd := newInstallCmd()
	cmd.SetArgs([]string{"--provider", "bogus"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), `unknown provider "bogus"`) {
		t.Fatalf("want an unknown-provider error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".env")); err == nil {
		t.Error("an unknown provider must be rejected before anything is written")
	}
}

func TestInstall_NoImportDoesNotClaimNoHistory(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	proj := filepath.Join(claudeDir, "projects", "-src-app")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","sessionId":"s1","cwd":"/src/app","timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"Refactor the tokenizer so the lexer handles unicode identifiers."}}`
	if err := os.WriteFile(filepath.Join(proj, "s1.jsonl"), []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})
	if strings.Contains(out, "no past sessions here") {
		t.Errorf("--no-import skipped the history; it shouldn't say there is none:\n%s", out)
	}
}

// --for an agent that isn't installed yet wires it without claiming it
// was found.
func TestInstall_ForAbsentAgentDoesNotSayFound(t *testing.T) {
	installSandbox(t)

	out := runInstallCaptured(t, installOpts{host: "gemini-cli", noImport: true})
	if strings.Contains(out, "Gemini CLI found") || !strings.Contains(out, "Gemini CLI: installed") {
		t.Errorf("want the wiring reported without \"found\":\n%s", out)
	}
}

// Muse has no binary and no hooks: install finds its workspace, writes
// shmem's connector there, and hands the capture job to the agent as a
// setup block.
func TestInstall_ForMuseWritesConnectorAndPrintsSetup(t *testing.T) {
	root, _, _ := installSandbox(t)
	ws := filepath.Join(t.TempDir(), "workspace")
	t.Setenv("MUSE_WORKSPACE", ws)

	out := runInstallCaptured(t, installOpts{host: "muse", noImport: true})

	conn := filepath.Join(ws, "custom-connectors", "custom.shmem")
	doc, err := os.ReadFile(filepath.Join(conn, "CONNECTOR.md"))
	if err != nil {
		t.Fatalf("CONNECTOR.md not written: %v", err)
	}
	if strings.Contains(string(doc), "{{") {
		t.Errorf("CONNECTOR.md has unfilled placeholders:\n%s", doc)
	}
	for _, want := range []string{"ask_memory", "call recall_memory", "SHMEM_CALLER_AGENT=muse", "share fetch-updates --take"} {
		if !strings.Contains(string(doc), want) {
			t.Errorf("CONNECTOR.md missing %q", want)
		}
	}
	yaml, err := os.ReadFile(filepath.Join(conn, "connector.yaml"))
	if err != nil || !strings.Contains(string(yaml), "include_in_prompt: true") {
		t.Errorf("connector.yaml: %v\n%s", err, yaml)
	}
	if st, err := os.Stat(filepath.Join(root, "muse")); err != nil || !st.IsDir() {
		t.Errorf("capture state dir not created: %v", err)
	}
	for _, want := range []string{
		"Muse: installed the shmem connector",
		"once its agent creates the capture job",
		"SHMEM SETUP FOR AI AGENTS",
		"only because your user asked you",
		"import --from muse",
		"share fetch-updates --check 2>/dev/null",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("install output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(strings.Join(detectConfiguredHosts(), ","), "muse") {
		t.Error("status should report muse as configured")
	}
}

// Muse runs the capture command in a fresh shell, in a directory of its
// own. So the pending file is named as that shell will find it, when the
// root was given as a relative path or has a space in it, and as
// ~/.shmem/muse/pending.json under the default root.
func TestMuseFill_PendingFileIsAShellArgument(t *testing.T) {
	envSandbox(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Each template's capture command, up to the pending file.
	commands := map[string]string{
		museConnectorDoc: "shmem import --from muse --project <project> ",
		museSetupBlock:   "shmem import --from muse --project muse-<chat name> ",
	}
	check := func(pending, turn string) {
		t.Helper()
		for tmpl, cmd := range commands {
			// One line, as the shell reads it.
			got := strings.Join(strings.Fields(strings.ReplaceAll(museFill(tmpl, "shmem", "shmem-mcp"), "\\\n", " ")), " ")
			if !strings.Contains(got, cmd+pending+" ") {
				t.Errorf("capture command should read %s%s; got:\n%s", cmd, pending, got)
			}
			// The in-conversation sync has its own file, so it can't
			// overwrite the scheduled job's.
			if tmpl == museConnectorDoc && !strings.Contains(got, cmd+turn+" ") {
				t.Errorf("in-conversation sync should read %s%s; got:\n%s", cmd, turn, got)
			}
		}
	}

	t.Setenv("SHMEM_ROOT", "my root")
	state := filepath.Join(wd, "my root", "muse")
	check(shellQuote(filepath.Join(state, "pending.json")), shellQuote(filepath.Join(state, "pending-turn.json")))

	t.Setenv("SHMEM_ROOT", "")
	check("~/.shmem/muse/pending.json", "~/.shmem/muse/pending-turn.json")
}

// A plain install, as a Muse agent runs it, detects the Muse runtime by
// any of its markers.
func TestInstall_DetectsMuse(t *testing.T) {
	for name, mark := range map[string]func(t *testing.T){
		"api socket": func(t *testing.T) { t.Setenv("HATCH_API_SOCKET", "/run/hatch.sock") },
		"JARVIS_ var and connectors dir": func(t *testing.T) {
			t.Setenv("JARVIS_USER_TIMEZONE", "America/New_York")
			if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), "workspace", "custom-connectors"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"opt dirs": func(t *testing.T) {
			for _, d := range []string{"muse", "hatch"} {
				if err := os.MkdirAll(filepath.Join(museOptRoot, "opt", d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			installSandbox(t)
			if musePresent() {
				t.Fatal("Muse detected before any marker was set")
			}
			mark(t)
			out := runInstallCaptured(t, installOpts{noImport: true})
			if !strings.Contains(out, "Muse found") || !strings.Contains(out, "SHMEM SETUP FOR AI AGENTS") {
				t.Errorf("Muse not detected:\n%s", out)
			}
		})
	}
}

// A sign that could belong to something else isn't Muse on its own.
func TestInstall_WeakSignAloneIsNotMuse(t *testing.T) {
	for name, mark := range map[string]func(t *testing.T){
		"/opt/muse alone": func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(museOptRoot, "opt", "muse"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"JARVIS_ var alone": func(t *testing.T) { t.Setenv("JARVIS_MODE", "x") },
		"connectors dir alone": func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), "workspace", "custom-connectors"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			installSandbox(t)
			mark(t)
			if musePresent() {
				t.Errorf("%s should not count as Muse", name)
			}
		})
	}
}

// After install --for muse, status lists Muse as connected.
func TestStatus_ListsMuseOnceConfigured(t *testing.T) {
	installSandbox(t)
	t.Setenv("MUSE_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	runInstallCaptured(t, installOpts{host: "muse", noImport: true})
	if got := strings.Join(connectedAgents(false, false), ","); !strings.Contains(got, "Muse") {
		t.Errorf("connectedAgents = %q, want Muse", got)
	}
}

// Muse runs each command in a fresh shell, so a custom root must ride on
// the commands install hands it, or they'd use ~/.shmem.
func TestInstall_ForMusePinsCustomRoot(t *testing.T) {
	root, _, _ := installSandbox(t)
	ws := filepath.Join(t.TempDir(), "workspace")
	t.Setenv("MUSE_WORKSPACE", ws)

	out := runInstallCaptured(t, installOpts{host: "muse", noImport: true})

	want := "SHMEM_ROOT=" + shellQuote(customRoot())
	if customRoot() == "" {
		t.Fatalf("sandbox root %s should be a custom root", root)
	}
	doc, err := os.ReadFile(filepath.Join(ws, "custom-connectors", "custom.shmem", "CONNECTOR.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"shmem ask", "shmem-mcp call", "shmem add"} {
		if !strings.Contains(string(doc), want+" ") || !strings.Contains(string(doc), cmd) {
			t.Errorf("CONNECTOR.md: %q not pinned to %s", cmd, want)
		}
	}
	if !strings.Contains(out, want+" shmem import --from muse") {
		t.Errorf("setup block's import isn't pinned to %s:\n%s", want, out)
	}
	// The capture command reads the pending file where the setup block
	// has the agent write it: that root's state directory.
	if pending := tildePath(filepath.Join(root, "muse", "pending.json")); !strings.Contains(string(doc), "--project <project> "+pending) {
		t.Errorf("CONNECTOR.md: capture command should read %s:\n%s", pending, doc)
	}
}

// The hook script the setup block has the agent create, run as Muse runs it:
// it loads wake and silent from $HATCH_HOOK_RUNTIME.
func TestMuseSetup_HookScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "my root"))
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	hookRuntime := filepath.Join(home, "runtime.sh")
	writeFile := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(hookRuntime, "wake() { echo \"wake $2\"; }\nsilent() { echo \"silent $2\"; }\n", 0o644)

	_, rest, ok := strings.Cut(museFill(museSetupBlock, "shmem", "shmem-mcp"), "     #!/usr/bin/env bash\n")
	script, _, closed := strings.Cut(rest, "\n     fi\n")
	if !ok || !closed {
		t.Fatal("setup.txt has no hook script")
	}
	script = strings.ReplaceAll("\n"+script+"\n     fi\n", "\n     ", "\n")

	for name, tc := range map[string]struct{ shmem, dryRun, want string }{
		"waiting":               {`[ "$*" = "share fetch-updates --check" ] && [ -n "$SHMEM_ROOT" ] && echo waiting`, "0", "wake {}\n"},
		"nothing":               {"exit 0", "1", "silent {}\n"},
		"an error":              {"echo broken >&2; exit 1", "0", "silent {}\n"},
		"an error in a dry run": {"exit 1", "1", ""},
	} {
		writeFile(filepath.Join(bin, "shmem"), "#!/bin/sh\n"+tc.shmem+"\n", 0o755)
		cmd := exec.Command(bash, "-c", script)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "HATCH_HOOK_RUNTIME=" + hookRuntime, "HATCH_HOOK_DRY_RUN=" + tc.dryRun}
		out, err := cmd.CombinedOutput()
		if (err != nil) != (tc.want == "") || string(out) != tc.want {
			t.Errorf("%s: %v, printed %q; want %q", name, err, out, tc.want)
		}
	}
}
