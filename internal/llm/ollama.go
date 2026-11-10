// Package llm — OllamaLLM: HTTP client for local Ollama inference.
package llm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OllamaLLM implements LLM using the Ollama HTTP API for local inference.
type OllamaLLM struct {
	BaseLLM
	Model         string
	BaseURL       string
	MaxRetries    int
	client        *http.Client
	healthChecked bool

	// Role is which shmem slot this client fills (QA vs routing), used
	// to name the right env var in error remediation.
	Role Role
}

// identity bundles the fields the error constructors need.
func (o *OllamaLLM) identity() providerIdentity {
	return providerIdentity{
		provider: "ollama",
		model:    o.Model,
		role:     o.Role,
		baseURL:  o.BaseURL,
	}
}

// NewOllamaLLM creates a new OllamaLLM client.
// model defaults to "qwen2.5:1.5b", baseURL defaults to "http://localhost:11434".
func NewOllamaLLM(model, baseURL string) *OllamaLLM {
	if model == "" {
		model = "qwen2.5:1.5b"
	}
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}
	o := &OllamaLLM{
		Model:      model,
		BaseURL:    strings.TrimRight(baseURL, "/"),
		MaxRetries: 3,
		client:     &http.Client{Timeout: 5 * time.Minute},
	}
	o.BaseLLM = BaseLLM{
		Call:             o.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return o
}

// ollamaRequest is the JSON body sent to /api/generate.
type ollamaRequest struct {
	Model   string         `json:"model"`
	Prompt  string         `json:"prompt"`
	Stream  bool           `json:"stream"`
	Options map[string]any `json:"options,omitempty"`
	Format  string         `json:"format,omitempty"`
}

// ollamaResponse is the JSON response from /api/generate.
type ollamaResponse struct {
	Response   string `json:"response"`
	DoneReason string `json:"done_reason,omitempty"`
}

// checkHealth does a fast connectivity check on first use.
func (o *OllamaLLM) checkHealth() error {
	if o.healthChecked {
		return nil
	}
	o.healthChecked = true

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(o.BaseURL + "/api/tags")
	if err != nil {
		return networkProviderError(o.identity(), fmt.Errorf("cannot reach Ollama at %s: %w", o.BaseURL, err))
	}
	resp.Body.Close()
	return nil
}

// call makes a single request to the Ollama API with retry logic.
func (o *OllamaLLM) call(prompt string, jsonMode bool) (string, error) {
	c, err := o.complete(prompt, jsonMode)
	return c.Text, err
}

// Complete is Generate plus whether the answer was cut off. shmem sends no
// num_predict, so the limit is the server's or the model's own, and
// MaxTokens is 0.
func (o *OllamaLLM) Complete(prompt string) (Completion, error) {
	return o.complete(prompt, false)
}

func (o *OllamaLLM) complete(prompt string, jsonMode bool) (Completion, error) {
	if err := o.checkHealth(); err != nil {
		return Completion{}, err
	}

	url := o.BaseURL + "/api/generate"

	req := ollamaRequest{
		Model:  o.Model,
		Prompt: prompt,
		Stream: false,
		Options: map[string]any{
			"temperature": 0.3,
		},
	}
	if jsonMode {
		req.Format = "json"
	}

	body, err := json.Marshal(req)
	if err != nil {
		return Completion{}, fmt.Errorf("marshal ollama request: %w", err)
	}

	var lastErr error
	for attempt := range o.MaxRetries {
		httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return Completion{}, fmt.Errorf("create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := o.client.Do(httpReq)
		if err != nil {
			lastErr = err
			if attempt < o.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, fmt.Errorf("ollama API call failed after %d attempts: %w", o.MaxRetries, lastErr)
		}

		// Limit response body to 50MB to prevent resource exhaustion
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			if attempt < o.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, fmt.Errorf("read response: %w", lastErr)
		}

		// A missing local model is the single most common Ollama
		// failure ("model 'x' not found, try pulling it first") and it
		// is terminal — no amount of retrying pulls the model.
		if resp.StatusCode != http.StatusOK {
			pe := httpProviderError(o.identity(), resp.StatusCode, string(respBody), url)
			if pe.Kind.Terminal() || attempt == o.MaxRetries-1 {
				return Completion{}, pe
			}
			lastErr = pe
			time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
			continue
		}

		var result ollamaResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			return Completion{}, fmt.Errorf("unmarshal ollama response: %w", err)
		}

		// "length": generation hit num_predict or the context limit.
		return Completion{
			Text:      strings.TrimSpace(result.Response),
			Truncated: result.DoneReason == "length",
		}, nil
	}
	return Completion{}, fmt.Errorf("ollama API call failed after %d attempts: %w", o.MaxRetries, lastErr)
}
