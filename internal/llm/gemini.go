package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// GeminiLLM implements LLM using the Google Gemini REST API. It backs two
// providers: first-party AI Studio (API-key auth) and Vertex AI (GCP bearer
// token). The request/response schema is identical; only the endpoint and auth
// differ, selected by whether tokenSource is set (see endpoints/call).
type GeminiLLM struct {
	BaseLLM
	Model      string
	APIKey     string
	BaseURL    string // override the canonical endpoint; useful for httptest
	MaxTokens  int
	MaxRetries int
	client     *http.Client

	// Vertex mode: when tokenSource is non-nil, this client talks to Vertex
	// AI instead of AI Studio — the endpoint becomes the regional aiplatform
	// host scoped to a GCP project/location, and requests carry a GCP bearer
	// token instead of an ?key= API key. Set by newVertexGemini.
	tokenSource    oauth2.TokenSource
	vertexProject  string
	vertexLocation string

	// Role is which shmem slot this client fills (QA vs routing), used
	// to name the right env var in error remediation.
	Role Role
}

// identity bundles the fields the error constructors need.
func (g *GeminiLLM) identity() providerIdentity {
	provider := "gemini"
	if g.tokenSource != nil {
		provider = "vertex"
	}
	return providerIdentity{
		provider: provider,
		model:    g.Model,
		role:     g.Role,
		baseURL:  g.BaseURL,
		apiKey:   g.APIKey,
	}
}

// endpoints returns the POST URL to call and a diagnostic URL safe to log
// (the AI-Studio API key rides in the query string, so it is stripped from the
// diagnostic form). In Vertex mode the URL is the regional aiplatform path and
// carries no secret, so both forms are identical.
func (g *GeminiLLM) endpoints() (reqURL, diagURL string) {
	if g.tokenSource != nil {
		base := g.BaseURL
		if base == "" {
			host := g.vertexLocation + "-aiplatform.googleapis.com"
			if g.vertexLocation == "global" {
				host = "aiplatform.googleapis.com"
			}
			base = "https://" + host
		}
		u := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:generateContent",
			base, g.vertexProject, g.vertexLocation, g.Model)
		return u, u
	}
	base := g.BaseURL
	if base == "" {
		base = geminiCanonicalBaseURL
	}
	diag := fmt.Sprintf("%s/models/%s:generateContent", base, g.Model)
	return diag + "?key=" + g.APIKey, diag
}

// geminiCanonicalBaseURL is the production Google Gemini endpoint.
// Tests override BaseURL on the struct to point at an httptest server.
const geminiCanonicalBaseURL = "https://generativelanguage.googleapis.com/v1beta"

// NewGeminiLLM creates a new GeminiLLM client.
// model defaults to DefaultGeminiModel. maxTokens defaults to 2048.
// Reads API key from SHMEM_GEMINI_API_KEY, then GEMINI_API_KEY.
func NewGeminiLLM(model, apiKey string, maxTokens int) (*GeminiLLM, error) {
	if model == "" {
		model = DefaultGeminiModel
	}
	if apiKey == "" {
		apiKey = geminiKey()
	}
	if apiKey == "" {
		return nil, fmt.Errorf("no API key for Gemini provider: set SHMEM_GEMINI_API_KEY or GEMINI_API_KEY")
	}
	if maxTokens <= 0 {
		maxTokens = 2048
	}

	g := &GeminiLLM{
		Model:      model,
		APIKey:     apiKey,
		MaxTokens:  maxTokens,
		MaxRetries: 6,
		client:     &http.Client{Timeout: 5 * time.Minute},
	}
	g.BaseLLM = BaseLLM{
		Call:             g.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return g, nil
}

// Gemini REST API request/response types.

type geminiRequest struct {
	Contents         []geminiContent  `json:"contents"`
	GenerationConfig *geminiGenConfig `json:"generationConfig,omitempty"`
}

type geminiContent struct {
	// Role is REQUIRED by Vertex AI's generateContent ("user"/"model") and
	// accepted (optional) by AI Studio, so we always send "user" for the
	// prompt. Omitting it makes Vertex 400 with "Please use a valid role".
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text string `json:"text"`
}

type geminiGenConfig struct {
	Temperature      float64 `json:"temperature"`
	MaxOutputTokens  int     `json:"maxOutputTokens,omitempty"`
	ResponseMimeType string  `json:"responseMimeType,omitempty"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// call makes a single request to the Gemini API with retry logic.
func (g *GeminiLLM) call(prompt string, jsonMode bool) (string, error) {
	c, err := g.complete(prompt, jsonMode)
	return c.Text, err
}

// Complete is Generate plus whether the answer stopped at MaxTokens.
func (g *GeminiLLM) Complete(prompt string) (Completion, error) {
	return g.complete(prompt, false)
}

func (g *GeminiLLM) complete(prompt string, jsonMode bool) (Completion, error) {
	url, diagURL := g.endpoints()

	req := geminiRequest{
		Contents: []geminiContent{
			{Role: "user", Parts: []geminiPart{{Text: prompt}}},
		},
		GenerationConfig: &geminiGenConfig{
			Temperature:     0.0,
			MaxOutputTokens: g.MaxTokens,
		},
	}
	if jsonMode {
		req.GenerationConfig.ResponseMimeType = "application/json"
	}

	body, err := json.Marshal(req)
	if err != nil {
		return Completion{}, fmt.Errorf("marshal gemini request: %w", err)
	}

	var lastErr error
	for attempt := range g.MaxRetries {
		httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return Completion{}, fmt.Errorf("create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if g.tokenSource != nil {
			tok, err := g.tokenSource.Token()
			if err != nil {
				return Completion{}, fmt.Errorf("vertex: get GCP access token: %w", err)
			}
			httpReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		}

		resp, err := g.client.Do(httpReq)
		if err != nil {
			lastErr = networkProviderError(g.identity(), err)
			if attempt < g.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, lastErr
		}

		respBody, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			if attempt < g.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, fmt.Errorf("read response: %w", lastErr)
		}

		// One classification point for every non-OK response. Terminal
		// failures (dead model, bad key, quota) return immediately
		// instead of burning the retry ladder on an answer that won't
		// change. Note the endpoint passed for diagnostics omits the
		// query string — the API key rides in it.
		if resp.StatusCode != http.StatusOK {
			pe := httpProviderError(g.identity(), resp.StatusCode, string(respBody), diagURL)
			if pe.Kind.Terminal() || attempt == g.MaxRetries-1 {
				return Completion{}, pe
			}
			lastErr = pe
			time.Sleep(geminiRetryWait(attempt, resp))
			continue
		}

		var result geminiResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			return Completion{}, fmt.Errorf("unmarshal gemini response: %w", err)
		}

		if result.Error != nil {
			return Completion{}, httpProviderError(g.identity(), resp.StatusCode, result.Error.Message, diagURL)
		}

		if len(result.Candidates) == 0 ||
			len(result.Candidates[0].Content.Parts) == 0 {
			// gemini-2.5 counts thinking against maxOutputTokens, so a
			// MAX_TOKENS stop can arrive with no parts at all.
			atLimit := len(result.Candidates) > 0 && result.Candidates[0].FinishReason == "MAX_TOKENS"
			return Completion{Truncated: atLimit, MaxTokens: g.MaxTokens}, nil
		}

		text := strings.TrimSpace(result.Candidates[0].Content.Parts[0].Text)

		// Strip thinking blocks (some Gemini models use them)
		if idx := strings.Index(text, "</think>"); idx >= 0 {
			text = strings.TrimSpace(text[idx+len("</think>"):])
		}

		return Completion{
			Text:      text,
			Truncated: result.Candidates[0].FinishReason == "MAX_TOKENS",
			MaxTokens: g.MaxTokens,
		}, nil
	}
	return Completion{}, fmt.Errorf("gemini API call failed after %d attempts: %w", g.MaxRetries, lastErr)
}

// geminiRetryWait computes the backoff for a retryable response.
// Exponential by attempt, with a floor and ceiling for 429s.
//
// The floor is 10s, not OpenAI's 5s, and unlike openAIRetryWait this
// deliberately ignores Retry-After: the Gemini API does not send it on the
// paths shmem uses, and honouring a header that never arrives would be
// untested code pretending to be a policy. Extracted from the retry loop so
// the policy can be tested without sleeping through it.
func geminiRetryWait(attempt int, resp *http.Response) time.Duration {
	wait := time.Duration(1<<uint(attempt)) * time.Second
	if resp.StatusCode != 429 {
		return wait
	}
	if wait < 10*time.Second {
		wait = 10 * time.Second
	}
	if wait > 60*time.Second {
		wait = 60 * time.Second
	}
	return wait
}
