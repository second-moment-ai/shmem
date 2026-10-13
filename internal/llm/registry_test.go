package llm

import (
	"strings"
	"testing"
)

// Registry tests pin the contract of NewLLM (provider dispatch +
// defaulting) and the env-var detection helpers. The dispatch
// matters because NewLLM is the single entry point — every other
// caller (CLI, MCP server, dashboard) routes through here. Wrong
// defaulting or a missed provider name means "shmem ask" silently
// uses the wrong model.

// NewLLM with provider="mock" never reads env vars and never errors;
// it's the safe-default fallback used in tests and when no API key
// is configured.
func TestNewLLM_MockNeedsNothing(t *testing.T) {
	l, err := NewLLM(ProviderConfig{Provider: "mock"})
	if err != nil {
		t.Fatalf("mock should always succeed: %v", err)
	}
	if l == nil {
		t.Fatal("mock LLM is nil")
	}
}

// Ollama is the default when Provider is unset (empty string).
// Without this fallback, "shmem ask" with a minimal config would
// error out instead of using local inference.
func TestNewLLM_EmptyProviderDefaultsToOllama(t *testing.T) {
	l, err := NewLLM(ProviderConfig{Provider: ""})
	if err != nil {
		t.Fatalf("empty provider should default to ollama: %v", err)
	}
	if _, ok := l.(*OllamaLLM); !ok {
		t.Errorf("empty provider produced %T, want *OllamaLLM", l)
	}
}

// Each named provider must construct successfully when the minimum
// requirements are present. The Anthropic case is the only one
// that doesn't need credentials at construction time (the SDK
// defers auth to first call), so it's safe in tests. Other API
// providers need a key — set via cfg.APIKey to avoid env var
// leakage between test runs.
func TestNewLLM_NamedProviders(t *testing.T) {
	// Clear all env-var sources of API keys so tests are
	// deterministic regardless of the developer's shell.
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY",
		"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY",
		"OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
	} {
		t.Setenv(k, "")
	}

	cases := []struct {
		name    string
		cfg     ProviderConfig
		wantErr bool
	}{
		// Anthropic SDK is lazy about auth — construction succeeds.
		// Calling it without a key would fail, but that's a different
		// test concern.
		{"anthropic no key", ProviderConfig{Provider: "anthropic"}, false},

		// OpenAI / Gemini / OpenRouter all require an API key.
		// Without one in env AND without one in cfg, construction
		// fails fast with a clear message.
		{"openai no key", ProviderConfig{Provider: "openai"}, true},
		{"gemini no key", ProviderConfig{Provider: "gemini"}, true},
		{"openrouter no key", ProviderConfig{Provider: "openrouter"}, true},

		// With cfg.APIKey supplied, the same providers construct.
		{"openai with key", ProviderConfig{Provider: "openai", APIKey: "test-key"}, false},
		{"gemini with key", ProviderConfig{Provider: "gemini", APIKey: "test-key"}, false},
		{"openrouter with key", ProviderConfig{Provider: "openrouter", APIKey: "test-key"}, false},

		// Mock is always available.
		{"mock", ProviderConfig{Provider: "mock"}, false},

		// Case-insensitive dispatch — users type "Anthropic" sometimes.
		{"case-insensitive", ProviderConfig{Provider: "ANTHROPIC"}, false},

		// Unknown provider name errors with a useful supported-list message.
		{"unknown provider", ProviderConfig{Provider: "claude-direct"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := NewLLM(c.cfg)
			if c.wantErr && err == nil {
				t.Errorf("want error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// Error text on an unknown provider must list the supported ones,
// so users get a self-correcting hint rather than a bare "unknown".
func TestNewLLM_UnknownProviderErrorListsSupported(t *testing.T) {
	_, err := NewLLM(ProviderConfig{Provider: "claude-direct"})
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, name := range []string{"ollama", "anthropic", "openai", "gemini", "openrouter", "mock"} {
		if !strings.Contains(msg, name) {
			t.Errorf("error message missing %q: %s", name, msg)
		}
	}
}

// Per-provider default model — wrong defaults silently route
// requests to the wrong model size. The defaults are part of the
// shipped contract.
func TestNewLLM_DefaultModels(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		apiKey   string
		role     Role
		want     string
	}{
		{name: "anthropic", provider: "anthropic", want: "claude-haiku-4-5-20251001"},
		{name: "gemini", provider: "gemini", apiKey: "test", want: "gemini-2.5-flash"},
		{name: "openrouter", provider: "openrouter", apiKey: "test", want: "google/gemini-2.5-flash"},
		{name: "ollama", provider: "ollama", want: "qwen2.5:1.5b"},

		// OpenAI is the one provider whose default is role-dependent:
		// its tiers span $0.20–$4 per MTok, so synthesis and routing
		// don't want the same model. See models.go.
		{name: "openai/qa", provider: "openai", apiKey: "test", role: RoleQA, want: "gpt-5.6-terra"},
		{name: "openai/routing", provider: "openai", apiKey: "test", role: RoleRouting, want: "gpt-5.6-luna"},
		// An unspecified role gets the QA default — the safer of the two
		// to guess, since it's the one whose output a user reads.
		{name: "openai/unspecified-role", provider: "openai", apiKey: "test", want: "gpt-5.6-terra"},

		// Other providers ignore the role.
		{name: "anthropic/routing", provider: "anthropic", role: RoleRouting, want: "claude-haiku-4-5-20251001"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Clear keys to make this test independent of dev env.
			for _, k := range []string{
				"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY",
				"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
				"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY",
				"OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
			} {
				t.Setenv(k, "")
			}
			l, err := NewLLM(ProviderConfig{Provider: c.provider, APIKey: c.apiKey, Role: c.role})
			if err != nil {
				t.Fatalf("construct %s: %v", c.provider, err)
			}
			// Each provider stores Model on its concrete struct.
			// We check via type assertion to surface the field; an
			// interface getter would be cleaner but the struct
			// types are already exported.
			var got string
			switch v := l.(type) {
			case *AnthropicLLM:
				got = v.Model
			case *OpenAILLM:
				got = v.Model
			case *GeminiLLM:
				got = v.Model
			case *OllamaLLM:
				got = v.Model
			}
			if got != c.want {
				t.Errorf("%s default model = %q, want %q", c.name, got, c.want)
			}
		})
	}
}

// detectProvider walks the env keys in a documented priority order:
// Anthropic > OpenAI > Gemini > OpenRouter. This is the auto-pick
// path when no SHMEM_QA_PROVIDER is set. Order matters because the
// user may have multiple API keys configured.
func TestDetectProvider_PriorityOrder(t *testing.T) {
	// Start from a clean slate.
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY",
		"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY",
		"OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
	} {
		t.Setenv(k, "")
	}

	cases := []struct {
		name string
		envs map[string]string
		want string
	}{
		{"nothing set", nil, ""},
		{"only openai", map[string]string{"OPENAI_API_KEY": "x"}, "openai"},
		{"only gemini", map[string]string{"GEMINI_API_KEY": "x"}, "gemini"},
		{"only openrouter", map[string]string{"OPENROUTER_API_KEY": "x"}, "openrouter"},
		{"only anthropic", map[string]string{"ANTHROPIC_API_KEY": "x"}, "anthropic"},
		{"anthropic beats openai", map[string]string{"ANTHROPIC_API_KEY": "a", "OPENAI_API_KEY": "o"}, "anthropic"},
		{"openai beats gemini", map[string]string{"OPENAI_API_KEY": "o", "GEMINI_API_KEY": "g"}, "openai"},
		{"gemini beats openrouter", map[string]string{"GEMINI_API_KEY": "g", "OPENROUTER_API_KEY": "r"}, "gemini"},
		{"SHMEM_* prefix is also recognized", map[string]string{"SHMEM_ANTHROPIC_KEY": "x"}, "anthropic"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Reset all then apply this case's envs.
			for _, k := range []string{
				"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY",
				"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
				"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY",
				"OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
			} {
				t.Setenv(k, "")
			}
			for k, v := range c.envs {
				t.Setenv(k, v)
			}
			got := detectProvider()
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// KnownProviders is the canonical list surfaced in CLI help text
// and error messages. Pin it so a future contributor adding a
// provider also remembers to update this list.
func TestKnownProviders(t *testing.T) {
	got := KnownProviders()
	want := []string{"ollama", "anthropic", "bedrock", "vertex", "openai", "gemini", "openrouter", "claude-cli", "codex-cli", "mock"}
	if len(got) != len(want) {
		t.Fatalf("got %d providers, want %d: %v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("provider %d = %q, want %q", i, got[i], w)
		}
	}
}
