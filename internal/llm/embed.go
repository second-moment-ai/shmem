package llm

import (
	"fmt"
	"os"
	"strings"
	"sync"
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
	return embedProvider(getenv)
}

// getenv is os.Getenv, named so resolution logic can take a lookup func.
func getenv(key string) string { return os.Getenv(key) }

func embedProvider(get func(string) string) string {
	for _, key := range []string{"SHMEM_EMBED_PROVIDER", "SHMEM_QA_PROVIDER", "SHMEM_LLM_PROVIDER"} {
		if p := get(key); p != "" {
			return p
		}
	}
	return "ollama"
}

// EmbedProviderSupported reports whether provider has an embedder
// implementation.
func EmbedProviderSupported(provider string) bool {
	switch strings.ToLower(provider) {
	case "potion", "ollama", "openai":
		return true
	}
	return false
}

// embedderCache holds one Embedder per (provider, model).
//
// The potion embedder owns a ~123 MB model, and the thing that makes a cache
// necessary rather than merely nice is that shmem treats disk as ground truth:
// a long-running shmem-mcp builds a fresh MemoryDB per operation. Without a
// cache that is a fresh PotionEmbedder per operation, each loading the model
// again (~41 ms) and never releasing it, because Embedder has no Close and
// MemoryDB.Close only closes the Store. Memory grows without bound in exactly
// the process that runs longest.
//
// Keyed by provider+model rather than held as a single global so that
// switching SHMEM_EMBED_MODEL still produces the right embedder — vectors are
// persisted under ModelID, and quietly serving a cached embedder from a
// different vector space would corrupt the index rather than slow it down.
//
// The encoder underneath is immutable and safe for concurrent use, so sharing
// one across databases is sound; the mutex guards only the map.
var (
	embedderMu    sync.Mutex
	embedderCache = map[string]Embedder{}
	// embedderErrs holds why a cached nil Embedder couldn't be built.
	embedderErrs = map[string]error{}
)

// EmbedderFromEnv returns the Embedder configured by environment variables
// (see EmbedConfigFromEnv): potion with DefaultPotionModel when nothing is
// set, nil when embeddings are turned off or the embedder can't be built
// (EmbedderError says why; WarnEmbedConfig warns).
//
// The returned Embedder is SHARED and owned by this package. Callers must not
// close it — see embedderCache.
func EmbedderFromEnv() Embedder {
	e, _ := embedderFor(EmbedConfigFromEnv())
	return e
}

// embedderKey keys embedderCache and embedderErrs.
func embedderKey(cfg EmbedConfig) string {
	return strings.ToLower(cfg.Provider) + "\x00" + cfg.Model
}

// embedderFor returns the cached embedder for cfg, building it on first
// use, and why it is nil when it is.
func embedderFor(cfg EmbedConfig) (Embedder, error) {
	if cfg.Off {
		return nil, nil
	}
	provider, model := cfg.Provider, cfg.Model
	key := embedderKey(cfg)

	embedderMu.Lock()
	defer embedderMu.Unlock()
	if e, ok := embedderCache[key]; ok {
		return e, embedderErrs[key]
	}
	e, err := newEmbedder(provider, model)
	if err != nil {
		// Reported by EmbedHealthFromEnv / WarnEmbedConfig, with the fix.
		embedderErrs[key] = err
	}
	// A nil Embedder is cached too: the failure is a bad provider name or a
	// missing key, neither of which changes within a process, and re-reporting
	// it per operation would turn one warning into a log flood.
	embedderCache[key] = e
	return e, err
}

// newEmbedder builds the embedder for provider and model, or says why it
// can't.
func newEmbedder(provider, model string) (Embedder, error) {
	switch strings.ToLower(provider) {
	case "potion":
		// Local static embeddings: in-process, no daemon, no key, no CGO.
		e, err := NewPotionEmbedder(model)
		if err != nil {
			return nil, err
		}
		return e, nil

	case "ollama":
		baseURL := os.Getenv("SHMEM_OLLAMA_URL")
		return NewOllamaEmbedder(model, baseURL), nil

	case "openai":
		baseURL := os.Getenv("SHMEM_OPENAI_BASE_URL")
		apiKey := os.Getenv("SHMEM_OPENAI_API_KEY")
		if apiKey == "" {
			apiKey = os.Getenv("OPENAI_API_KEY")
		}
		e, err := NewOpenAIEmbedder(model, baseURL, apiKey)
		if err != nil {
			return nil, err
		}
		return e, nil

	default:
		return nil, fmt.Errorf("embedding provider %q has no embeddings API — set SHMEM_EMBED_PROVIDER=potion, ollama or openai", provider)
	}
}

// EmbedderError returns why EmbedderFromEnv returned nil for the current
// configuration, or nil if it didn't (or hasn't been asked yet).
func EmbedderError() error {
	_, err := embedderFor(EmbedConfigFromEnv())
	return err
}
