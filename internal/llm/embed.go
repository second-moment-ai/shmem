package llm

import (
	"fmt"
	"os"
	"strings"
)

// Embedder produces dense vector representations of text.
// Embed returns one embedding per input text, in the same order.
// Implementations may return ErrNotSupported for providers that lack an
// embeddings endpoint.
type Embedder interface {
	Embed(texts []string) ([][]float32, error)
	// ModelID is a stable identifier (provider:model) used as the
	// persistence key for stored vectors, so switching models re-embeds
	// rather than reusing vectors from a different model's space.
	ModelID() string
}

// EmbedProviderFromEnv resolves the provider used for the embedding index:
// SHMEM_EMBED_PROVIDER, then SHMEM_QA_PROVIDER, then SHMEM_LLM_PROVIDER,
// then "ollama". SHMEM_EMBED_PROVIDER exists because the QA/LLM provider may
// have no embeddings API at all (anthropic, bedrock, gemini) — without a
// dedicated override, those users could never enable the embedding index.
func EmbedProviderFromEnv() string {
	for _, key := range []string{"SHMEM_EMBED_PROVIDER", "SHMEM_QA_PROVIDER", "SHMEM_LLM_PROVIDER"} {
		if p := os.Getenv(key); p != "" {
			return p
		}
	}
	return "ollama"
}

// EmbedProviderSupported reports whether provider has an embedder
// implementation.
func EmbedProviderSupported(provider string) bool {
	switch strings.ToLower(provider) {
	case "ollama", "openai":
		return true
	}
	return false
}

// EmbedderFromEnv constructs an Embedder based on environment variables.
// Returns nil (disabled, no error) when SHMEM_EMBED_MODEL is not set.
// Returns nil with a warning logged when the configured provider doesn't
// support embeddings.
//
// The embedding provider comes from EmbedProviderFromEnv; the embedding
// model is read from SHMEM_EMBED_MODEL.
func EmbedderFromEnv() Embedder {
	model := os.Getenv("SHMEM_EMBED_MODEL")
	if model == "" {
		return nil
	}

	provider := EmbedProviderFromEnv()

	switch strings.ToLower(provider) {
	case "potion":
		// Local static embeddings: in-process, no daemon, no key, no CGO.
		e, err := NewPotionEmbedder(model)
		if err != nil {
			fmt.Fprintf(os.Stderr, "shmem: embedding disabled: %v\n", err)
			return nil
		}
		return e

	case "ollama":
		baseURL := os.Getenv("SHMEM_OLLAMA_URL")
		return NewOllamaEmbedder(model, baseURL)

	case "openai":
		baseURL := os.Getenv("SHMEM_OPENAI_BASE_URL")
		apiKey := os.Getenv("SHMEM_OPENAI_API_KEY")
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		e, err := NewOpenAIEmbedder(model, baseURL, apiKey)
		if err != nil {
			fmt.Fprintf(os.Stderr, "shmem: embedding disabled: %v\n", err)
			return nil
		}
		return e

	default:
		fmt.Fprintf(os.Stderr, "shmem: SHMEM_EMBED_MODEL set but provider %q does not support embeddings — set SHMEM_EMBED_PROVIDER=ollama or openai\n", provider)
		return nil
	}
}
