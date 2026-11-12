package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDetectOllamaRunning_DaemonDown is the lock-on guarantee for the
// fast-fail path: when ollama is on PATH but no daemon answers, the
// probe must return false within the configured timeout — never hang.
func TestDetectOllamaRunning_DaemonDown(t *testing.T) {
	// Point at a port we know is closed (loopback, unassigned).
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	prev := ollamaURLOverride
	ollamaURLOverride = func() string { return os.Getenv("SHMEM_OLLAMA_URL") }
	defer func() { ollamaURLOverride = prev }()

	start := time.Now()
	got := ollamaDaemonReachable()
	elapsed := time.Since(start)
	if got {
		t.Errorf("ollamaDaemonReachable() = true with no daemon")
	}
	if elapsed > 3*time.Second {
		t.Errorf("ollamaDaemonReachable took %v (probe budget is 1s)", elapsed)
	}
}

// TestDetectOllamaRunning_DaemonUp confirms that a 2xx response on
// /api/tags flips detection true. Uses httptest to stand in for the
// real daemon — we don't require Ollama to be installed in CI.
func TestDetectOllamaRunning_DaemonUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, `{"models":[]}`)
	}))
	defer srv.Close()

	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
	prev := ollamaURLOverride
	ollamaURLOverride = func() string { return os.Getenv("SHMEM_OLLAMA_URL") }
	defer func() { ollamaURLOverride = prev }()

	if !ollamaDaemonReachable() {
		t.Errorf("ollamaDaemonReachable() = false against a live test daemon")
	}
}

// === ensureProviderConfigured detection-order tests ====================

// envSandbox sets up an isolated SHMEM_ROOT and resets ALL provider
// env vars so the test is not polluted by the developer's shell.
func envSandbox(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), ".shmem")
	t.Setenv("SHMEM_ROOT", root)

	for _, k := range []string{
		"SHMEM_QA_PROVIDER",
		"SHMEM_LLM_PROVIDER",
		"SHMEM_QA_MODEL",
		"SHMEM_OPENAI_BASE_URL",
		"SHMEM_ANTHROPIC_KEY",
		"ANTHROPIC_API_KEY",
		"SHMEM_OPENAI_API_KEY",
		"OPENAI_API_KEY",
		"SHMEM_GEMINI_API_KEY",
		"GEMINI_API_KEY",
		"SHMEM_OPENROUTER_API_KEY",
		"OPENROUTER_API_KEY",
		"SHMEM_OLLAMA_URL",
		"CLAUDE_CODE_USE_BEDROCK",
		"CLAUDE_CODE_USE_VERTEX",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	// No real agent CLI: a signed-in claude or codex on the developer's
	// PATH would otherwise win detection.
	t.Setenv("PATH", t.TempDir()+":/usr/bin:/bin")
	return root
}

// stubOllamaProbe overrides the Ollama URL override hook for a test,
// returning a value that resolves to either an unreachable port (down)
// or a live test server (up). Restores the previous override on cleanup.
func stubOllamaProbe(t *testing.T, urlGetter func() string) {
	t.Helper()
	prev := ollamaURLOverride
	ollamaURLOverride = urlGetter
	t.Cleanup(func() { ollamaURLOverride = prev })
}

func TestInstallHosts_ClaudeCodePresence(t *testing.T) {
	// No agent env vars and no agent binaries on PATH (mimics a user
	// running `shmem install` from their own terminal on a machine where
	// Claude Code has only left its config directory behind).
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())

	claude := installHosts()[0]
	if claude.name != "claude-code" {
		t.Fatalf("first install host = %q, want claude-code", claude.name)
	}
	if claude.present() {
		t.Fatal("empty home should not detect Claude Code")
	}
	if err := os.MkdirAll(home+"/.claude", 0o700); err != nil {
		t.Fatal(err)
	}
	if !claude.present() {
		t.Error("with ~/.claude present, Claude Code should be detected")
	}

	// CLAUDE_CONFIG_DIR relocates the config directory.
	moved := filepath.Join(t.TempDir(), "claude-config")
	if err := os.MkdirAll(moved, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", moved)
	if got := claudeConfigDir(); got != moved {
		t.Errorf("claudeConfigDir() = %q, want %q", got, moved)
	}
}

// === detectProviderFromEnv tests =======================================

// TestDetectProviderFromEnv_ReturnsEmptyOnNothing — pre-v0.2.4 this
// returned "mock", masking the unconfigured state. New behavior: ""
// is the signal for "no provider available."
func TestDetectProviderFromEnv_ReturnsEmptyOnNothing(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	stubOllamaProbe(t, func() string { return os.Getenv("SHMEM_OLLAMA_URL") })

	if got := detectProviderFromEnv(); got != "" {
		t.Errorf("detectProviderFromEnv() = %q, want \"\"", got)
	}
}

// TestDetectProviderFromEnv_KeyWins — API keys take priority over
// Ollama detection (which would also pass in the test server below).
func TestDetectProviderFromEnv_KeyWins(t *testing.T) {
	envSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	// Even though a daemon would respond, the key takes precedence.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"models":[]}`)
	}))
	defer srv.Close()
	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
	stubOllamaProbe(t, func() string { return os.Getenv("SHMEM_OLLAMA_URL") })

	if got := detectProviderFromEnv(); got != "anthropic" {
		t.Errorf("detectProviderFromEnv() = %q, want anthropic", got)
	}
}

// lookPathOllama is a small helper to keep the test bodies tight.
func lookPathOllama() (string, error) {
	return exec.LookPath("ollama")
}

// A provider choice at init covers BOTH roles: SHMEM_QA_PROVIDER and
// SHMEM_LLM_PROVIDER land in .env together, so a fresh install never
// warns "no SHMEM_LLM_PROVIDER set" (#482). An explicitly-set routing
// provider is never clobbered.
func TestWriteProviderEnv_WritesBothRoles(t *testing.T) {
	root := envSandbox(t)

	if err := writeProviderEnv("openai"); err != nil {
		t.Fatalf("writeProviderEnv: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(root, ".env"))
	for _, want := range []string{"SHMEM_QA_PROVIDER=openai", "SHMEM_LLM_PROVIDER=openai"} {
		if !strings.Contains(string(data), want) {
			t.Errorf(".env missing %s; got:\n%s", want, string(data))
		}
	}
}

func TestWriteProviderEnv_KeepsExplicitRoutingProvider(t *testing.T) {
	root := envSandbox(t)
	t.Setenv("SHMEM_LLM_PROVIDER", "ollama")

	if err := writeProviderEnv("bedrock"); err != nil {
		t.Fatalf("writeProviderEnv: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(data), "SHMEM_QA_PROVIDER=bedrock") {
		t.Errorf(".env missing SHMEM_QA_PROVIDER=bedrock; got:\n%s", string(data))
	}
	if strings.Contains(string(data), "SHMEM_LLM_PROVIDER=") {
		t.Errorf(".env must not gain SHMEM_LLM_PROVIDER when one is already set; got:\n%s", string(data))
	}
}
