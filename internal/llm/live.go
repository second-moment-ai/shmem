package llm

import (
	"os"
	"strings"
)

// The live share path: per-turn share scans on a fast model. EXPERIMENTAL.

// Usage is one call's token accounting.
type Usage struct {
	Input, Output, CacheRead, CacheWrite int64
}

// PrefixedGenerator is an LLM that can mark a repeated prompt prefix for
// the provider's prompt cache.
type PrefixedGenerator interface {
	GeneratePrefixed(prefix, rest string) (string, Usage, error)
	GenerateBlocks(prefix string, log []string, tail string) (string, Usage, error)
}

// NewLiveLLMFromEnv creates the live path's LLM: SHMEM_LIVE_MODEL on the
// scan provider when that is Anthropic (default: the scan model), with
// reasoning per SHMEM_LIVE_THINKING ("off", the default; "low"; or
// "default" for the model's own). Any other provider gets the scan LLM.
func NewLiveLLMFromEnv() (LLM, error) {
	provider, _ := FirstEnv(ScanProviderChain...)
	resolved, _ := resolveProvider(provider)
	if !strings.EqualFold(resolved, "anthropic") {
		return NewScanLLMFromEnv()
	}
	model := os.Getenv("SHMEM_LIVE_MODEL")
	if model == "" {
		model, _ = ScanModel()
	}
	a, err := NewAnthropicLLM(model, 2048)
	if err != nil {
		return nil, err
	}
	a.Role = RoleQA
	switch t := os.Getenv("SHMEM_LIVE_THINKING"); t {
	case "", "off":
		a.Thinking = "off"
	case "low":
		a.Thinking = "low"
	}
	return a, nil
}

// NewLiveMintLLMFromEnv is the live path's model for minted forms
// (redactions, narrations, and their checks): SHMEM_LIVE_MINT_MODEL, or
// nil when unset, meaning the live model itself.
func NewLiveMintLLMFromEnv() (LLM, error) {
	model := os.Getenv("SHMEM_LIVE_MINT_MODEL")
	if model == "" {
		return nil, nil
	}
	a, err := NewAnthropicLLM(model, 2048)
	if err != nil {
		return nil, err
	}
	a.Role = RoleQA
	a.Thinking = "off"
	return a, nil
}
