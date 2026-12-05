package llm

import "testing"

// The embedding provider must be resolvable independently of the QA/LLM
// provider: Anthropic (and Bedrock, Gemini, ...) have no embeddings API, so
// without a dedicated override the embedding index is unreachable for those
// users no matter what they configure (#374).
func TestEmbedderFromEnvDedicatedProvider(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("SHMEM_LLM_PROVIDER", "anthropic")

	e := EmbedderFromEnv()
	if e == nil {
		t.Fatal("SHMEM_EMBED_PROVIDER=ollama should yield an embedder even when the QA/LLM provider is anthropic")
	}
	if got := e.ModelID(); got != "ollama:nomic-embed-text" {
		t.Errorf("ModelID() = %q, want %q", got, "ollama:nomic-embed-text")
	}
}

func TestEmbedderFromEnvDedicatedProviderOpenAI(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "text-embedding-3-small")
	t.Setenv("SHMEM_EMBED_PROVIDER", "openai")
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("OPENAI_API_KEY", "test-key")

	e := EmbedderFromEnv()
	if e == nil {
		t.Fatal("SHMEM_EMBED_PROVIDER=openai should yield an embedder even when the QA provider is anthropic")
	}
	if got := e.ModelID(); got != "openai:text-embedding-3-small" {
		t.Errorf("ModelID() = %q, want %q", got, "openai:text-embedding-3-small")
	}
}

// A non-potion provider has no default model, so naming one without a
// model leaves the index off rather than guessing.
func TestEmbedderFromEnvUnsetModelDisabled(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")

	if e := EmbedderFromEnv(); e != nil {
		t.Errorf("EmbedderFromEnv() = %v, want nil when SHMEM_EMBED_MODEL is unset", e)
	}
}

func TestEmbedderFromEnvUnsupportedProviderDisabled(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("SHMEM_EMBED_PROVIDER", "")
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")

	if e := EmbedderFromEnv(); e != nil {
		t.Errorf("EmbedderFromEnv() = %v, want nil for a provider with no embeddings API", e)
	}
}

func TestEmbedProviderFromEnvFallbackChain(t *testing.T) {
	cases := []struct {
		name                       string
		embedProv, qaProv, llmProv string
		want                       string
	}{
		{"dedicated wins", "ollama", "anthropic", "anthropic", "ollama"},
		{"falls back to qa", "", "openai", "anthropic", "openai"},
		{"falls back to llm", "", "", "openai", "openai"},
		{"default ollama", "", "", "", "ollama"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHMEM_EMBED_PROVIDER", tc.embedProv)
			t.Setenv("SHMEM_QA_PROVIDER", tc.qaProv)
			t.Setenv("SHMEM_LLM_PROVIDER", tc.llmProv)
			if got := EmbedProviderFromEnv(); got != tc.want {
				t.Errorf("EmbedProviderFromEnv() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEmbedProviderSupported(t *testing.T) {
	for provider, want := range map[string]bool{
		"potion": true, "ollama": true, "openai": true, "OpenAI": true,
		"anthropic": false, "bedrock": false, "gemini": false, "openrouter": false, "": false,
	} {
		if got := EmbedProviderSupported(provider); got != want {
			t.Errorf("EmbedProviderSupported(%q) = %v, want %v", provider, got, want)
		}
	}
}
