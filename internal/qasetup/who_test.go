package qasetup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// sandbox gives the test its own shmem root and no LLM.
func sandbox(t *testing.T) (envFile string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	vars := append(append([]string{DetectedVar}, llm.QAProviderChain...), llm.QAModelChain...)
	for _, k := range append(vars, "ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY", "OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX") {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	return filepath.Join(root, ".env")
}

func signIn(t *testing.T, answers bool) {
	t.Helper()
	if _, _, err := remotes.Swap(remotes.Remote{Name: "acct", URL: "https://memory.example.com/mcp", Token: "t", Answers: answers}); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("acct"); err != nil {
		t.Fatal(err)
	}
}

func TestWho(t *testing.T) {
	const key = "ANTHROPIC_API_KEY"
	for name, tc := range map[string]struct {
		env      map[string]string
		detected string // a provider shmem found and saved
		remote   string // "", "answers" or "plain"
		want     Answerer
	}{
		"nothing":                         {want: Nobody},
		"key":                             {env: map[string]string{key: "k"}, want: Local},
		"plain server":                    {remote: "plain", want: Account},
		"plain server, key":               {remote: "plain", env: map[string]string{key: "k"}, want: Local},
		"answering server":                {remote: "answers", want: Account},
		"answering server, stray key":     {remote: "answers", env: map[string]string{key: "k"}, want: Account},
		"answering server, found earlier": {remote: "answers", env: map[string]string{key: "k"}, detected: "anthropic", want: Account},
		"answering server, chosen LLM":    {remote: "answers", env: map[string]string{key: "k", "SHMEM_QA_PROVIDER": "anthropic"}, want: Local},
		// An agent that starts MCP servers without its own API keys.
		"plain server, found earlier, key gone": {remote: "plain", detected: "anthropic", want: Account},
		"found earlier, key gone":               {detected: "anthropic", want: Local},
		"chosen LLM, key gone":                  {remote: "answers", env: map[string]string{"SHMEM_QA_PROVIDER": "openai"}, want: Local},
	} {
		t.Run(name, func(t *testing.T) {
			sandbox(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.detected != "" {
				if err := Save(Choice{Provider: tc.detected}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.remote != "" {
				signIn(t, tc.remote == "answers")
			}
			if got := Who(); got != tc.want {
				t.Errorf("Who() = %d, want %d", got, tc.want)
			}
		})
	}
}

// Naming a provider makes it chosen, even the one shmem had found.
func TestWriteProviderIsAChoice(t *testing.T) {
	envFile := sandbox(t)
	if err := Save(Choice{Provider: "openai"}); err != nil {
		t.Fatal(err)
	}
	if got := Chosen(); got != "" {
		t.Fatalf("Chosen() after Save = %q, want none", got)
	}
	if err := WriteProvider("openai"); err != nil {
		t.Fatal(err)
	}
	if got := Chosen(); got != "openai" {
		t.Errorf("Chosen() after WriteProvider = %q, want openai", got)
	}
	if data, _ := os.ReadFile(envFile); strings.Contains(string(data), DetectedVar) {
		t.Errorf("env file still marks the provider as found:\n%s", data)
	}
}

// The mark is about the env file's provider: the same one set in the shell,
// or in an agent's MCP config, is a choice, and stays one.
func TestShellProviderIsAChoice(t *testing.T) {
	envFile := sandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "k")
	if err := Save(Choice{Provider: "anthropic"}); err != nil {
		t.Fatal(err)
	}
	signIn(t, true)
	if Who() != Account {
		t.Fatal("the account should answer over a provider shmem found")
	}
	inShell := map[string]bool{"SHMEM_QA_PROVIDER": true}
	was := setBeforeEnvFile
	setBeforeEnvFile = func(name string) bool { return inShell[name] }
	t.Cleanup(func() { setBeforeEnvFile = was })
	if Who() != Local || Chosen() != "anthropic" {
		t.Error("a provider set in the shell should answer")
	}
	if _, name, err := UseAccount(); err != nil || name != "SHMEM_QA_PROVIDER" {
		t.Errorf("UseAccount in that shell: inShell = %q, err = %v", name, err)
	}
	if data, _ := os.ReadFile(envFile); strings.Contains(string(data), "SHMEM_QA_PROVIDER") {
		t.Errorf("env file still names a provider:\n%s", data)
	}
	// Started by a shmem that had loaded the env file: both came from there.
	t.Setenv(DetectedVar, "anthropic")
	inShell[DetectedVar] = true
	if Chosen() != "" {
		t.Error("a provider passed on by another shmem counts as chosen")
	}
}

func TestUseAccount(t *testing.T) {
	envFile := sandbox(t)
	if _, _, err := UseAccount(); err != ErrNotSignedIn {
		t.Fatalf("not signed in: err = %v, want ErrNotSignedIn", err)
	}
	signIn(t, false)
	before := "# mine\nSHMEM_QA_PROVIDER=ollama\nexport SHMEM_LLM_PROVIDER=ollama\nSHMEM_QA_MODEL=qwen3\nOPENAI_API_KEY=k\nSHMEM_CALLER_USER=dana\n"
	if err := os.WriteFile(envFile, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
	t.Setenv("SHMEM_LLM_PROVIDER", "ollama")
	t.Setenv("SHMEM_QA_MODEL", "qwen3")
	t.Setenv("OPENAI_API_KEY", "k")
	if Who() != Local {
		t.Fatal("a chosen LLM should answer before the switch")
	}
	rem, inShell, err := UseAccount()
	if err != nil || rem.Name != "acct" || inShell != "" {
		t.Fatalf("UseAccount = %q, %q, %v", rem.Name, inShell, err)
	}
	if Who() != Account {
		t.Error("the account should answer after the switch")
	}
	data, _ := os.ReadFile(envFile)
	if want := "# mine\nOPENAI_API_KEY=k\nSHMEM_CALLER_USER=dana\n"; string(data) != want {
		t.Errorf("env file = %q, want %q", data, want)
	}
	// Signing in again keeps the choice, though the server doesn't offer.
	signIn(t, false)
	if Who() != Account {
		t.Error("the switch was lost at the next sign-in")
	}
	// One set in the shell can't be removed from here; say which it is.
	t.Setenv("SHMEM_LLM_PROVIDER", "gemini")
	if _, inShell, err = UseAccount(); err != nil || inShell != "SHMEM_LLM_PROVIDER" {
		t.Errorf("shell override: inShell = %q, err = %v", inShell, err)
	}
}

// A project the account doesn't hold is answered about here when possible.
func TestLocalOnlyProjects(t *testing.T) {
	sandbox(t)
	signIn(t, true)
	if err := projects.SetLocalOnly("diary", true); err != nil {
		t.Fatal(err)
	}
	if WhoFor("diary") != Account || WhoFor("work") != Account {
		t.Error("with no LLM here the account answers about everything")
	}
	if n := UnsearchedNote("diary", false); !strings.Contains(n, "diary") || !strings.Contains(n, "shmem query") {
		t.Errorf("note about a local-only project = %q", n)
	}
	if n := UnsearchedNote("work", false); n != "" {
		t.Errorf("note about a synced project = %q, want none", n)
	}
	if n := UnsearchedNote("work", true); !strings.Contains(n, "1 project on this machine isn't synced") {
		t.Errorf("note when nothing was found = %q", n)
	}
	t.Setenv("ANTHROPIC_API_KEY", "k")
	if WhoFor("diary") != Local {
		t.Error("an LLM here should answer about a local-only project")
	}
	if WhoFor("work") != Account || WhoFor("") != Account {
		t.Error("the account should still answer the rest")
	}
}

// The server is told which project a question was asked in, but not the name
// of one kept off the account.
func TestAskAccountNear(t *testing.T) {
	sandbox(t)
	var near any
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, r *mcp.CallToolRequest, _ struct {
		Question string `json:"question"`
	}) (*mcp.CallToolResult, any, error) {
		near = r.Params.GetMeta()[remotedb.NearProjectMeta]
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "yes"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Put(remotes.Remote{Name: "acct", URL: ts.URL, Token: "t", Answers: true}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetLocalOnly("diary", true); err != nil {
		t.Fatal(err)
	}
	for project, want := range map[string]any{"work": "work", "diary": nil} {
		if _, _, err := AskAccount(context.Background(), "q", remotedb.AskOptions{Near: project}); err != nil {
			t.Fatal(err)
		}
		if near != want {
			t.Errorf("asked in %s: the server was told %v, want %v", project, near, want)
		}
	}
}

func TestMissingKey(t *testing.T) {
	sandbox(t)
	if err := MissingKey(); err != nil {
		t.Errorf("nothing configured: %v", err)
	}
	t.Setenv("SHMEM_QA_PROVIDER", "openai")
	err := MissingKey()
	if err == nil || !strings.Contains(err.Error(), "OPENAI_API_KEY") || strings.Contains(err.Error(), "--provider account") {
		t.Errorf("signed out: %v", err)
	}
	signIn(t, true)
	if err = MissingKey(); err == nil || !strings.Contains(err.Error(), "shmem install --provider account") {
		t.Errorf("signed in: %v", err)
	}
	t.Setenv("OPENAI_API_KEY", "k")
	if err := MissingKey(); err != nil {
		t.Errorf("with the key: %v", err)
	}
}
