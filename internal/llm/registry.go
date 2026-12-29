package llm

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// ProviderConfig holds all settings needed to create an LLM provider.
type ProviderConfig struct {
	Provider  string // "ollama", "anthropic", "bedrock", "vertex", "openai", "gemini", "openrouter", "mock"
	Model     string
	MaxTokens int
	BaseURL   string                 // for ollama and openai
	APIKey    string                 // override (normally read from env)
	ExtraBody map[string]interface{} // extra fields merged into request JSON (e.g., OpenRouter provider routing)
	// Role marks this client as the QA or routing slot. Purely for
	// diagnostics: it lets a provider error name the exact env var whose
	// value is wrong instead of listing both and hoping. Optional —
	// direct NewLLM callers (benchmarks) can leave it empty.
	Role Role
}

// NewLLM creates an LLM from an explicit ProviderConfig.
func NewLLM(cfg ProviderConfig) (LLM, error) {
	// Resolve the default model once, role-aware, instead of per
	// provider case. OpenAI's routing default differs from its QA
	// default (see models.go), and resolving that in one place is what
	// keeps the runtime, `config show`, and the remediation text in an
	// error message all quoting the same string.
	//
	// bedrock is excluded deliberately: its default depends on the AWS
	// region, which isn't known until NewBedrockLLM resolves it. mock
	// has no model.
	if cfg.Model == "" {
		switch strings.ToLower(cfg.Provider) {
		case "bedrock", "vertex", "mock", ProviderClaudeCLI, ProviderCodexCLI:
			// resolved elsewhere (bedrock: region-dependent; vertex:
			// family-dependent, in NewVertexLLM), or not applicable (mock)
		default:
			cfg.Model = DefaultModelForRole(cfg.Provider, cfg.Role)
		}
	}

	switch strings.ToLower(cfg.Provider) {
	case "anthropic":
		maxTokens := cfg.MaxTokens
		if maxTokens <= 0 {
			maxTokens = DefaultRoutingMaxTokens
		}
		l, err := NewAnthropicLLM(cfg.Model, maxTokens)
		if err != nil {
			return nil, err
		}
		l.Role = cfg.Role
		return l, nil

	case "bedrock":
		maxTokens := cfg.MaxTokens
		if maxTokens <= 0 {
			maxTokens = DefaultRoutingMaxTokens
		}
		// Model default resolves inside NewBedrockLLM once the region is known
		// (the valid inference-profile prefix is region-dependent); region
		// resolves there too (SHMEM_AWS_REGION → AWS chain).
		l, err := NewBedrockLLM(cfg.Model, maxTokens, "")
		if err != nil {
			return nil, err
		}
		l.Role = cfg.Role
		return l, nil

	case "openai":
		l, err := NewOpenAILLM(cfg.Model, cfg.BaseURL, cfg.APIKey, cfg.MaxTokens)
		if err != nil {
			return nil, err
		}
		l.Role = cfg.Role
		if len(cfg.ExtraBody) > 0 {
			l.ExtraBody = cfg.ExtraBody
		}
		return l, nil

	case "gemini":
		l, err := NewGeminiLLM(cfg.Model, cfg.APIKey, cfg.MaxTokens)
		if err != nil {
			return nil, err
		}
		l.Role = cfg.Role
		return l, nil

	case "vertex":
		// Gemini and Claude on Google Vertex AI. Model, project, and
		// location resolve inside NewVertexLLM (the model family determines
		// the request encoding; project/location come from SHMEM_VERTEX_*).
		// It returns either *GeminiLLM or *AnthropicLLM, so set Role on
		// whichever concrete type came back.
		l, err := NewVertexLLM(cfg.Model, cfg.MaxTokens, "", "")
		if err != nil {
			return nil, err
		}
		switch v := l.(type) {
		case *GeminiLLM:
			v.Role = cfg.Role
		case *AnthropicLLM:
			v.Role = cfg.Role
		}
		return l, nil

	case "openrouter":
		l, err := NewOpenRouterLLM(cfg.Model, cfg.APIKey, cfg.MaxTokens)
		if err != nil {
			return nil, err
		}
		l.Role = cfg.Role
		if len(cfg.ExtraBody) > 0 {
			l.ExtraBody = cfg.ExtraBody
		}
		return l, nil

	case "mock":
		return NewMockLLM(), nil

	case ProviderClaudeCLI, ProviderCodexCLI:
		return NewAgentCLILLM(strings.ToLower(cfg.Provider), cfg.Model)

	case "ollama", "":
		if cfg.BaseURL == "" {
			cfg.BaseURL = ollamaBaseURLFromEnv()
		}
		l := NewOllamaLLM(cfg.Model, cfg.BaseURL)
		l.Role = cfg.Role
		return l, nil

	default:
		return nil, fmt.Errorf("unknown LLM provider %q (supported: ollama, anthropic, bedrock, vertex, openai, gemini, openrouter, claude-cli, codex-cli, mock)", cfg.Provider)
	}
}

// The resolution chains for provider and model, in precedence order. These
// are the single source of truth: the runtime resolves through them, and so
// must every surface that REPORTS what the runtime will do — `shmem admin
// models`, `shmem config show`, the MCP startup validation, and the telemetry
// heartbeat. Those are mirrors, and a mirror that drifts tells the user their
// configuration is something other than what it is.
//
// The ordering encodes one rule: role-specific beats general. SHMEM_QA_* and
// SHMEM_LLM_* pick a provider for one role; SHMEM_PROVIDER / SHMEM_MODEL set
// both at once and are the documented default, since one choice covering both
// roles is what `shmem init` has written since #484. SHMEM_LLM_* stays last in
// the QA chains to preserve the long-standing fallback for anyone who
// configured only the routing role.
var (
	QAProviderChain      = []string{"SHMEM_QA_PROVIDER", "SHMEM_PROVIDER", "SHMEM_LLM_PROVIDER"}
	QAModelChain         = []string{"SHMEM_QA_MODEL", "SHMEM_MODEL", "SHMEM_LLM_MODEL"}
	RoutingProviderChain = []string{"SHMEM_LLM_PROVIDER", "SHMEM_PROVIDER"}
	RoutingModelChain    = []string{"SHMEM_LLM_MODEL", "SHMEM_MODEL"}
)

// FirstEnv returns the value of the first non-empty variable in names, and
// which name supplied it. When none is set it returns "" and names[0], so
// callers reporting "where did this come from" name the variable a user would
// most likely reach for.
func FirstEnv(names ...string) (value, from string) {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v, n
		}
	}
	return "", names[0]
}

// NewLLMFromEnv creates the routing LLM from SHMEM_LLM_* (or SHMEM_PROVIDER /
// SHMEM_MODEL) environment variables.
//
// Resolution + loud-on-fallback (v0.2.5):
//   - explicit SHMEM_LLM_PROVIDER → use it, no warning
//   - unset + any API key in env → auto-detect, warn so the user knows which
//     provider was picked (the silent auto-detect path was the source of the
//     "why are my answers worse on the new machine" debug session)
//   - unset + no keys → fall back to ollama, warn loudly that the user is
//     about to hit a localhost service that likely isn't running
//
// Deliberately NO runtime fallback to SHMEM_QA_PROVIDER: that would
// silently provision a full cloud routing client (latency, per-call
// cost, SHMEM_AWS_AUTH_REFRESH per invocation) for bedrock/vertex QA
// users who never chose it — providers detectProvider() deliberately
// excludes as unprobeable. One provider choice covering both roles is
// `shmem init`'s job: writeProviderEnv records BOTH env vars
// explicitly, where the user can see and edit them.
func NewLLMFromEnv() (LLM, error) {
	provider, providerVar := FirstEnv(RoutingProviderChain...)
	resolved, source := resolveProvider(provider)
	announceProvider("routing", providerVar, resolved, source)
	model, _ := FirstEnv(RoutingModelChain...)
	return NewLLM(ProviderConfig{
		Provider:  resolved,
		Model:     model,
		BaseURL:   OpenAIBaseURLFor(resolved),
		MaxTokens: DefaultRoutingMaxTokens,
		Role:      RoleRouting,
	})
}

// NewQALLMFromEnv creates the QA synthesis LLM from SHMEM_QA_* environment
// variables, falling back to SHMEM_PROVIDER / SHMEM_MODEL and then SHMEM_LLM_*
// if QA-specific vars are unset.
// If no provider is explicitly set, auto-detects from available API keys.
func NewQALLMFromEnv() (LLM, error) {
	provider, providerVar := FirstEnv(QAProviderChain...)
	resolved, source := resolveProvider(provider)
	announceProvider("QA", providerVar, resolved, source)

	model, _ := FirstEnv(QAModelChain...)

	return NewLLM(ProviderConfig{
		Provider:  resolved,
		Model:     model,
		BaseURL:   OpenAIBaseURLFor(resolved),
		MaxTokens: QAMaxTokens(),
		Role:      RoleQA,
	})
}

// QAMaxTokens is the QA LLM's output-token limit: SHMEM_QA_MAX_TOKENS
// when it is a positive integer, else DefaultQAMaxTokens. An invalid
// value warns and falls back rather than failing ask.
func QAMaxTokens() int {
	v := os.Getenv("SHMEM_QA_MAX_TOKENS")
	if v == "" {
		return DefaultQAMaxTokens
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		warn.Warnf("config", "SHMEM_QA_MAX_TOKENS=%q is not a positive integer; using %d", v, DefaultQAMaxTokens)
		return DefaultQAMaxTokens
	}
	return n
}

// The scan role is share scans and distillation: the share-rules
// evaluation behind nominations, run after sessions and, on a server,
// for every account that has turned sharing on. It inherits the QA
// provider and model; SHMEM_SCAN_PROVIDER / SHMEM_SCAN_MODEL set it
// apart, e.g. a cheaper model for a server's background scans.
var (
	ScanProviderChain = append([]string{"SHMEM_SCAN_PROVIDER"}, QAProviderChain...)
	ScanModelChain    = append([]string{"SHMEM_SCAN_MODEL"}, QAModelChain...)
)

// ScanModel resolves the scan model and the variable it came from.
// A SHMEM_SCAN_PROVIDER other than the QA provider does not inherit the
// QA model, which names a model of another provider: without
// SHMEM_SCAN_MODEL it gets that provider's default, and model is "".
func ScanModel() (model, from string) {
	if v := os.Getenv("SHMEM_SCAN_MODEL"); v != "" {
		return v, "SHMEM_SCAN_MODEL"
	}
	if sp := os.Getenv("SHMEM_SCAN_PROVIDER"); sp != "" {
		qp, _ := FirstEnv(QAProviderChain...)
		if resolved, _ := resolveProvider(qp); !strings.EqualFold(sp, resolved) {
			return "", "SHMEM_SCAN_MODEL"
		}
	}
	return FirstEnv(QAModelChain...)
}

// NewScanLLMFromEnv creates the scan LLM: SHMEM_SCAN_PROVIDER /
// SHMEM_SCAN_MODEL, else the QA provider and model.
func NewScanLLMFromEnv() (LLM, error) {
	provider, providerVar := FirstEnv(ScanProviderChain...)
	if provider == "" {
		_, providerVar = FirstEnv(QAProviderChain...) // inherited: point at the QA setting
	}
	resolved, source := resolveProvider(provider)
	announceProvider("scan", providerVar, resolved, source)
	model, _ := ScanModel()
	return NewLLM(ProviderConfig{
		Provider:  resolved,
		Model:     model,
		BaseURL:   OpenAIBaseURLFor(resolved),
		MaxTokens: DefaultQAMaxTokens,
		Role:      RoleQA,
	})
}

// providerSource describes how a provider value was resolved. The string is
// part of warning messages — keep them user-readable.
type providerSource string

const (
	providerSourceExplicit   providerSource = "explicit"      // env var set by user
	providerSourceAutoDetect providerSource = "auto-detected" // inferred from API key in env
	providerSourceFallback   providerSource = "fallback"      // no signal, default to ollama
)

// resolveProvider returns the effective provider plus a label for how it was
// chosen. Called from both NewLLMFromEnv and NewQALLMFromEnv so the routing
// and QA paths share the same loud-on-fallback logic.
func resolveProvider(explicit string) (string, providerSource) {
	if explicit != "" {
		return explicit, providerSourceExplicit
	}
	if p := detectProvider(); p != "" {
		return p, providerSourceAutoDetect
	}
	return "ollama", providerSourceFallback
}

// announceProvider emits stderr warnings for the non-explicit resolution
// paths. The explicit case is silent (the user told us what they want).
// Auto-detect warns once per provider so users know which key shmem picked
// up — was the headline gotcha behind the "answers are different on each
// machine" debug session. Fallback to ollama warns loudly because that's
// almost always wrong unless localhost ollama is genuinely running.
func announceProvider(role, envVar, provider string, source providerSource) {
	switch source {
	case providerSourceAutoDetect:
		warn.Warnf("provider",
			"no %s set; auto-detected '%s' from API keys in env — write %s=%s to %s to make this explicit",
			envVar, provider, envVar, provider, envFileHint())
	case providerSourceFallback:
		warn.Warnf("provider",
			"no %s LLM configured and no API keys in env; defaulting to ollama@%s — set %s or add an API key (ANTHROPIC_API_KEY / OPENAI_API_KEY / GEMINI_API_KEY) to %s",
			role, llmBaseURLOrDefault(), envVar, envFileHint())
	}
}

// llmBaseURLOrDefault returns the Ollama URL for warning messages.
func llmBaseURLOrDefault() string {
	if u := os.Getenv("SHMEM_OLLAMA_URL"); u != "" {
		return u
	}
	return DefaultOllamaBaseURL
}

// detectProvider infers the provider from available API keys.
func detectProvider() string {
	for _, p := range []string{"anthropic", "openai", "gemini", "openrouter"} {
		if HasCredential(p) {
			return p
		}
	}
	return ""
}

// OpenAIBaseURLFor returns SHMEM_OPENAI_BASE_URL when provider is openai,
// and "" for every other provider. The variable points at an
// OpenAI-compatible API; handing it to Ollama would send Ollama requests
// there instead of to SHMEM_OLLAMA_URL. Callers building a ProviderConfig
// from env use this rather than reading the variable directly.
func OpenAIBaseURLFor(provider string) string {
	if !strings.EqualFold(provider, "openai") {
		return ""
	}
	return os.Getenv("SHMEM_OPENAI_BASE_URL")
}

// KnownProviders returns the list of supported provider names.
func KnownProviders() []string {
	return []string{"ollama", "anthropic", "bedrock", "vertex", "openai", "gemini", "openrouter", ProviderClaudeCLI, ProviderCodexCLI, "mock"}
}
