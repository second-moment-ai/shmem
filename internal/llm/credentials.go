package llm

import (
	"os"
	"strings"
)

// Credential and endpoint resolution, in one place.
//
// Each provider constructor used to inline its own key-precedence
// ladder (SHMEM_<X>_API_KEY, then <X>_API_KEY). That was fine while
// construction was the only consumer, but model discovery
// (modelsapi.go) and the config doctor need the same answers without
// building an LLM first — and two copies of a precedence rule is how
// "shmem picked up the wrong key" bugs happen. The constructors now call
// these too, so there is exactly one definition of "which key wins".

const (
	// openAIDefaultBaseURL is the canonical OpenAI API root, used when
	// SHMEM_OPENAI_BASE_URL is unset.
	openAIDefaultBaseURL = "https://api.openai.com/v1"

	// anthropicAPIVersion is the version header the Anthropic REST API
	// requires. The Go SDK sets this itself on generation calls; we only
	// need it for the raw /v1/models GET in modelsapi.go.
	anthropicAPIVersion = "2023-06-01"
)

func anthropicKey() string {
	return firstNonEmpty(os.Getenv("SHMEM_ANTHROPIC_KEY"), os.Getenv("ANTHROPIC_API_KEY"))
}

func openAIKey() string {
	return firstNonEmpty(os.Getenv("SHMEM_OPENAI_API_KEY"), os.Getenv("OPENAI_API_KEY"))
}

func geminiKey() string {
	return firstNonEmpty(os.Getenv("SHMEM_GEMINI_API_KEY"), os.Getenv("GEMINI_API_KEY"))
}

func openRouterKey() string {
	return firstNonEmpty(os.Getenv("SHMEM_OPENROUTER_API_KEY"), os.Getenv("OPENROUTER_API_KEY"))
}

// ollamaBaseURLFromEnv returns the Ollama endpoint, honoring
// SHMEM_OLLAMA_URL.
func ollamaBaseURLFromEnv() string {
	if u := os.Getenv("SHMEM_OLLAMA_URL"); u != "" {
		return u
	}
	return DefaultOllamaBaseURL
}

// HasCredential reports whether a usable credential exists for the
// provider. Presence is necessary but not sufficient for a working
// setup — that's the whole lesson of the dead-model incident — so
// callers should follow this with VerifyModel rather than stopping here.
func HasCredential(provider string) bool {
	switch strings.ToLower(provider) {
	case "anthropic":
		return anthropicKey() != ""
	case "openai":
		return openAIKey() != ""
	case "gemini":
		return geminiKey() != ""
	case "openrouter":
		return openRouterKey() != ""
	case "ollama", "mock", "bedrock", "vertex", "":
		// ollama needs no key (reachability is the real check), mock
		// needs nothing, and bedrock/vertex use a cloud credential chain
		// (AWS / GCP ADC) that we can't probe cheaply without a call.
		return true
	default:
		return false
	}
}

// DefaultModelForRole returns the model shmem uses for a provider in a
// given role when the user hasn't pinned one.
//
// OpenAI is the only provider that differentiates — see models.go for
// why. Everything else returns its single default for either role, so
// callers can use this uniformly without knowing which providers split.
func DefaultModelForRole(provider string, role Role) string {
	if role == RoleRouting && strings.EqualFold(provider, "openai") {
		return DefaultOpenAIRoutingModel
	}
	return DefaultModelFor(provider)
}

// DefaultModelFor returns the model shmem uses for a provider when the
// user hasn't pinned one. Exported so the CLI's config/status output and
// error remediation quote the same string the runtime will resolve to.
// This is the QA-role default; use DefaultModelForRole when the role is
// known.
//
// bedrock is absent on purpose: its default is region-dependent and is
// resolved inside NewBedrockLLM once the region is known.
func DefaultModelFor(provider string) string {
	switch strings.ToLower(provider) {
	case "anthropic":
		return DefaultAnthropicModel
	case "openai":
		return DefaultOpenAIModel
	case "gemini":
		return DefaultGeminiModel
	case "openrouter":
		return DefaultOpenRouterModel
	case "ollama", "":
		return DefaultOllamaModel
	default:
		return ""
	}
}

// defaultModelFor is the unexported spelling used by error remediation.
func defaultModelFor(provider string, role Role) string {
	return DefaultModelForRole(provider, role)
}
