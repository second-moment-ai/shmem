package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// TestProviderRequiredBlock_DelimitersAreStable pins the literal
// delimiter strings. AI agents pattern-match on these exactly; a
// silent rename would break every downstream agent install.
// Bumping the delimiter is intentionally a breaking change and must
// be coordinated with docs/install.md.
func TestProviderRequiredBlock_DelimitersAreStable(t *testing.T) {
	if ProviderRequiredOpen != "=== shmem: PROVIDER_REQUIRED ===" {
		t.Errorf("ProviderRequiredOpen drifted: got %q", ProviderRequiredOpen)
	}
	if ProviderRequiredClose != "=== END shmem: PROVIDER_REQUIRED ===" {
		t.Errorf("ProviderRequiredClose drifted: got %q", ProviderRequiredClose)
	}
}

// TestPrintProviderRequiredBlock_ContainsAllThreeOptions verifies the
// rendered block contains the three documented onramps (Ollama,
// Anthropic key, hosted) and is bracketed by the open/close delimiters.
func TestPrintProviderRequiredBlock_ContainsAllThreeOptions(t *testing.T) {
	var buf bytes.Buffer
	printProviderRequiredBlock(&buf)
	got := buf.String()

	if !strings.HasPrefix(got, ProviderRequiredOpen+"\n") {
		t.Errorf("block does not start with open delimiter; got:\n%s", got)
	}
	if !strings.Contains(got, "\n"+ProviderRequiredClose+"\n") {
		t.Errorf("block does not contain close delimiter; got:\n%s", got)
	}

	for _, needle := range []string{
		"brew install ollama",
		"ollama pull qwen2.5:1.5b",
		"ollama.com/install.sh",
		"ANTHROPIC_API_KEY",
		"console.anthropic.com",
		"--token sk-shm-",
		"hello@secondmoment.ai",
		"shmem remote add origin",
	} {
		if !strings.Contains(got, needle) {
			t.Errorf("rendered block missing required string %q\nfull block:\n%s", needle, got)
		}
	}
}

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

// TestEnsureProvider_ExistingEnvVarSkips — Step 1 of the detection
// chain. When SHMEM_QA_PROVIDER is already set, we no-op and return
// it. Critical for re-running `shmem init` not clobbering config.
func TestEnsureProvider_ExistingEnvVarSkips(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("SHMEM_QA_MODEL", "claude-haiku-4-5-20251001")

	var stdout, stderr bytes.Buffer
	cfg, err := ensureProviderConfiguredWith(bufio.NewReader(strings.NewReader("")), &stdout, &stderr, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if cfg.Provider != "anthropic" || cfg.Model != "claude-haiku-4-5-20251001" {
		t.Errorf("cfg = %+v, want anthropic/haiku", cfg)
	}
	if !strings.Contains(stdout.String(), "already configured") {
		t.Errorf("stdout missing 'already configured' marker:\n%s", stdout.String())
	}
}

// TestEnsureProvider_KeyInEnvWritesProvider — Step 2. An API key in
// env means the user already supplied a credential; we write the
// matching provider to .env without prompting.
func TestEnsureProvider_KeyInEnvWritesProvider(t *testing.T) {
	root := envSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")

	var stdout, stderr bytes.Buffer
	cfg, err := ensureProviderConfiguredWith(bufio.NewReader(strings.NewReader("")), &stdout, &stderr, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if cfg.Provider != "anthropic" {
		t.Errorf("cfg.Provider = %q, want anthropic", cfg.Provider)
	}

	// .env file should contain the provider line.
	data, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(data), "SHMEM_QA_PROVIDER=anthropic") {
		t.Errorf(".env missing SHMEM_QA_PROVIDER=anthropic; got:\n%s", string(data))
	}
}

// TestEnsureProvider_OllamaAsLastResort — with no API key, no agent
// sign-in and no remote, a running Ollama with a model pulled is used,
// with the note that local answers are slower and weaker.
func TestEnsureProvider_OllamaAsLastResort(t *testing.T) {
	root := envSandbox(t)
	ollamaWithModel(t)

	var stdout, stderr bytes.Buffer
	cfg, err := ensureProviderConfiguredWith(bufio.NewReader(strings.NewReader("")), &stdout, &stderr, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if cfg.Provider != "ollama" || cfg.Model != llm.DefaultOllamaModel {
		t.Errorf("cfg = %+v, want ollama/%s", cfg, llm.DefaultOllamaModel)
	}
	if !strings.Contains(stdout.String(), "Local models answer slowly") {
		t.Errorf("stdout should carry the local-model note; got:\n%s", stdout.String())
	}
	data, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(data), "SHMEM_QA_PROVIDER=ollama") {
		t.Errorf(".env missing SHMEM_QA_PROVIDER=ollama; got:\n%s", string(data))
	}
}

// TestEnsureProvider_AgentSignInBeatsOllama — init detects the way
// install does, so a signed-in Claude Code wins over a running Ollama.
func TestEnsureProvider_AgentSignInBeatsOllama(t *testing.T) {
	envSandbox(t)
	ollamaWithModel(t)
	bin := t.TempDir()
	claude := "#!/bin/sh\n[ \"$1\" = auth ] && echo '{\"loggedIn\":true}'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(claude), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")

	var stdout, stderr bytes.Buffer
	cfg, err := ensureProviderConfiguredWith(bufio.NewReader(strings.NewReader("")), &stdout, &stderr, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if cfg.Provider != llm.ProviderClaudeCLI {
		t.Errorf("cfg.Provider = %q, want %s", cfg.Provider, llm.ProviderClaudeCLI)
	}
}

// ollamaWithModel serves an Ollama daemon with shmem's default model
// pulled.
func ollamaWithModel(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"models":[{"name":%q}]}`, llm.DefaultOllamaModel)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
}

// TestEnsureProvider_NonInteractive_NoProvider_EmitsBlock — Step 6.
// Non-interactive (stdin is a bytes.Buffer), no keys, no Ollama: the
// PROVIDER_REQUIRED block goes to stdout with the literal delimiters.
// This is the agent-relayable contract.
func TestEnsureProvider_NonInteractive_NoProvider_EmitsBlock(t *testing.T) {
	envSandbox(t)
	// Point Ollama probe at an unreachable port so detection fails fast.
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	stubOllamaProbe(t, func() string { return os.Getenv("SHMEM_OLLAMA_URL") })

	var stdout, stderr bytes.Buffer
	cfg, err := ensureProviderConfiguredWith(bufio.NewReader(strings.NewReader("")), &stdout, &stderr, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if cfg.Provider != "" {
		t.Errorf("cfg.Provider = %q, want \"\" (unconfigured)", cfg.Provider)
	}
	got := stdout.String()
	if !strings.Contains(got, ProviderRequiredOpen) {
		t.Errorf("stdout missing open delimiter %q; got:\n%s", ProviderRequiredOpen, got)
	}
	if !strings.Contains(got, ProviderRequiredClose) {
		t.Errorf("stdout missing close delimiter %q; got:\n%s", ProviderRequiredClose, got)
	}
	// Stderr should also nudge.
	if !strings.Contains(stderr.String(), "PROVIDER_REQUIRED block above") {
		t.Errorf("stderr missing block reference; got:\n%s", stderr.String())
	}
}

// TestEnsureProvider_NonInteractive_NoBlockWhenProviderSet —
// regression: with a key in env, we must NOT print the
// PROVIDER_REQUIRED block. Existing users must see no behavior change.
func TestEnsureProvider_NonInteractive_NoBlockWhenProviderSet(t *testing.T) {
	envSandbox(t)
	t.Setenv("OPENAI_API_KEY", "sk-test")

	var stdout, stderr bytes.Buffer
	_, err := ensureProviderConfiguredWith(bufio.NewReader(strings.NewReader("")), &stdout, &stderr, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(stdout.String(), ProviderRequiredOpen) {
		t.Errorf("PROVIDER_REQUIRED block leaked when a provider key was set; stdout:\n%s", stdout.String())
	}
}

// TestEnsureProvider_Interactive_DeclineOllamaInstall — user types "n"
// when prompted to install Ollama, falls through to the legacy prompt.
// We feed a follow-on "5\n" (mock) so the prompt resolves cleanly.
// Interactive with nothing configured goes straight to the provider chooser;
// it must NOT lead with an Ollama install offer (Ollama is off the critical
// path — a deliberate choice, not the default). Picking mock (choice 5) from
// the chooser succeeds without ever touching Ollama.
func TestEnsureProvider_Interactive_ChooserLeadsNoOllamaOffer(t *testing.T) {
	root := envSandbox(t)
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1") // unreachable
	stubOllamaProbe(t, func() string { return os.Getenv("SHMEM_OLLAMA_URL") })

	stdin := strings.NewReader("5\n") // pick "mock" directly from the chooser
	var stdout, stderr bytes.Buffer

	cfg, err := ensureProviderConfiguredWith(bufio.NewReader(stdin), &stdout, &stderr, true)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if cfg.Provider != "mock" {
		t.Errorf("cfg.Provider = %q, want mock", cfg.Provider)
	}
	// The Ollama install offer writes to the passed stdout writer; its
	// absence proves we no longer lead with it.
	if strings.Contains(stdout.String(), "Install it now?") {
		t.Errorf("should not lead with an Ollama install offer; got:\n%s", stdout.String())
	}
	data, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(data), "SHMEM_QA_PROVIDER=mock") {
		t.Errorf(".env missing SHMEM_QA_PROVIDER=mock; got:\n%s", string(data))
	}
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
