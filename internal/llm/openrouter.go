package llm

import (
	"fmt"
	"net/http"
)

const openRouterBaseURL = "https://openrouter.ai/api/v1"

// openRouterTransport adds OpenRouter-specific headers to every request.
type openRouterTransport struct {
	base http.RoundTripper
}

func (t *openRouterTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("HTTP-Referer", "https://github.com/second-moment-ai/shmem")
	req.Header.Set("X-Title", "shmem")
	return t.base.RoundTrip(req)
}

// NewOpenRouterLLM creates an LLM client that uses OpenRouter's API.
// OpenRouter is an OpenAI-compatible aggregator providing access to many models.
// apiKey is read from the provided value, then SHMEM_OPENROUTER_API_KEY, then OPENROUTER_API_KEY.
func NewOpenRouterLLM(model, apiKey string, maxTokens int) (*OpenAILLM, error) {
	if apiKey == "" {
		apiKey = openRouterKey()
	}
	if apiKey == "" {
		return nil, fmt.Errorf("no API key for OpenRouter provider: set SHMEM_OPENROUTER_API_KEY or OPENROUTER_API_KEY")
	}

	llm, err := NewOpenAILLM(model, openRouterBaseURL, apiKey, maxTokens)
	if err != nil {
		return nil, err
	}
	// Report failures as openrouter, not openai — same wire format,
	// different dashboard, different model catalog.
	llm.Provider = "openrouter"

	// Inject custom transport for OpenRouter headers
	llm.client.Transport = &openRouterTransport{
		base: http.DefaultTransport,
	}

	return llm, nil
}
