package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// OpenAILLM implements LLM using any OpenAI-compatible Chat Completions API.
// Works with OpenAI, Together AI, Fireworks AI, Groq, Amazon Bedrock (Mantle),
// and any other service exposing the OpenAI chat completions format.
type OpenAILLM struct {
	BaseLLM
	Model      string
	BaseURL    string
	APIKey     string
	MaxTokens  int
	MaxRetries int
	ExtraBody  map[string]interface{} // extra fields merged into request JSON
	client     *http.Client

	// Provider is the name reported in errors. OpenRouter reuses this
	// client wholesale, and telling a user "openai rejected your model"
	// when they configured openrouter sends them to the wrong dashboard.
	Provider string
	// Role is which shmem slot this client fills (QA vs routing). Only
	// used to name the right env var in error remediation.
	Role Role
}

// identity bundles the fields the error constructors need.
func (o *OpenAILLM) identity() providerIdentity {
	p := o.Provider
	if p == "" {
		p = "openai"
	}
	return providerIdentity{
		provider: p,
		model:    o.Model,
		role:     o.Role,
		baseURL:  o.BaseURL,
		apiKey:   o.APIKey,
	}
}

// NewOpenAILLM creates a new OpenAI-compatible LLM client.
// model is required. baseURL defaults to "https://api.openai.com/v1".
// apiKey is read from the provided value, then SHMEM_OPENAI_API_KEY, then OPENAI_API_KEY.
func NewOpenAILLM(model, baseURL, apiKey string, maxTokens int) (*OpenAILLM, error) {
	if model == "" {
		return nil, fmt.Errorf("model name required for OpenAI provider")
	}
	if baseURL == "" {
		baseURL = openAIDefaultBaseURL
	}
	if apiKey == "" {
		apiKey = openAIKey()
	}
	if apiKey == "" {
		return nil, fmt.Errorf("no API key for OpenAI provider: set SHMEM_OPENAI_API_KEY or OPENAI_API_KEY")
	}
	if maxTokens <= 0 {
		maxTokens = 2048
	}

	o := &OpenAILLM{
		Model:      model,
		BaseURL:    strings.TrimRight(baseURL, "/"),
		APIKey:     apiKey,
		MaxTokens:  maxTokens,
		MaxRetries: 6,
		Provider:   "openai",
		client:     &http.Client{Timeout: 5 * time.Minute},
	}
	o.BaseLLM = BaseLLM{
		Call:             o.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return o, nil
}

// openaiMessage is a chat message in the OpenAI format.
type openaiMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// openaiRequest is the JSON body for /chat/completions.
//
// MaxTokens vs MaxCompletionTokens: OpenAI's reasoning-family models
// (gpt-5+, o1, o3, o4) deprecated `max_tokens` in favor of
// `max_completion_tokens`. Same numeric meaning; just a rename. Sending
// the old field to a new model returns a 400. Detection lives in
// usesCompletionTokensField below — keyed off the model name so
// Together / OpenRouter / etc. (which proxy OpenAI-compat APIs but
// stick with `max_tokens`) keep working.
type openaiRequest struct {
	Model               string                 `json:"model"`
	Messages            []openaiMessage        `json:"messages"`
	Temperature         float64                `json:"temperature,omitempty"`
	MaxTokens           int                    `json:"max_tokens,omitempty"`
	MaxCompletionTokens int                    `json:"max_completion_tokens,omitempty"`
	ResponseFormat      *openaiRespFmt         `json:"response_format,omitempty"`
	ExtraFields         map[string]interface{} `json:"-"` // merged into JSON body (e.g., OpenRouter provider routing)
}

// usesCompletionTokensField reports whether the named model is in the
// OpenAI reasoning family that requires `max_completion_tokens` instead
// of `max_tokens`. Conservative: only matches OpenAI-native model names
// (no slashes), so proxied OpenAI-compat models like
// "openai/gpt-oss-120b" served by Together AI keep the old field.
func usesCompletionTokensField(model string) bool {
	if strings.ContainsRune(model, '/') {
		return false
	}
	prefixes := []string{"gpt-5", "gpt-6", "o1", "o3", "o4"}
	for _, p := range prefixes {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (r openaiRequest) MarshalJSON() ([]byte, error) {
	type Alias openaiRequest
	data, err := json.Marshal(Alias(r))
	if err != nil || len(r.ExtraFields) == 0 {
		return data, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return data, nil
	}
	for k, v := range r.ExtraFields {
		m[k] = v
	}
	return json.Marshal(m)
}

type openaiRespFmt struct {
	Type string `json:"type"`
}

// openaiResponse is the JSON response from /chat/completions.
type openaiResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// reasoningRetryTokens is the output budget for the one retry made when a
// model returns no answer because it hit MaxTokens: reasoning models (GLM,
// DeepSeek-R1) can spend a whole output budget on thinking. Only that
// retry uses it, so models whose output limit is below it are unaffected
// unless they fail that way.
const reasoningRetryTokens = 16384

// ErrOutputBudgetExhausted is returned when a model used its whole output
// budget, including the larger retry, without producing an answer. It is a
// model outcome, not an infrastructure failure: callers that score answers
// should score it as an empty answer rather than drop the question.
var ErrOutputBudgetExhausted = errors.New("output budget exhausted without an answer")

// call makes a single request to the OpenAI-compatible API with retry logic.
func (o *OpenAILLM) call(prompt string, jsonMode bool) (string, error) {
	c, err := o.callBudget(prompt, jsonMode, o.MaxTokens)
	return c.Text, err
}

// Complete is Generate plus whether the answer stopped at MaxTokens.
func (o *OpenAILLM) Complete(prompt string) (Completion, error) {
	return o.callBudget(prompt, false, o.MaxTokens)
}

func (o *OpenAILLM) callBudget(prompt string, jsonMode bool, maxTokens int) (Completion, error) {
	url := o.BaseURL + "/chat/completions"

	req := openaiRequest{
		Model:       o.Model,
		Temperature: 0.0,
		Messages: []openaiMessage{
			{Role: "user", Content: prompt},
		},
		ExtraFields: o.ExtraBody,
	}
	if usesCompletionTokensField(o.Model) {
		req.MaxCompletionTokens = maxTokens
		// Reasoning models reject `temperature` too — only the default
		// (1.0) is allowed. Drop the field so the server uses its default.
		req.Temperature = 0
	} else {
		req.MaxTokens = maxTokens
	}
	if jsonMode {
		req.ResponseFormat = &openaiRespFmt{Type: "json_object"}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return Completion{}, fmt.Errorf("marshal openai request: %w", err)
	}

	var lastErr error
	for attempt := range o.MaxRetries {
		httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return Completion{}, fmt.Errorf("create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)

		resp, err := o.client.Do(httpReq)
		if err != nil {
			lastErr = networkProviderError(o.identity(), err)
			if attempt < o.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, lastErr
		}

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

		// One classification point for every non-OK response. Terminal
		// failures (dead model, bad key, exhausted quota, bad base URL)
		// return immediately: retrying a 404 six times with exponential
		// backoff spends ~63s of wall clock to arrive at the same 404,
		// and the user reads that as "shmem hung" rather than "my
		// configured model is gone".
		if resp.StatusCode != http.StatusOK {
			pe := httpProviderError(o.identity(), resp.StatusCode, string(respBody), url)
			if pe.Kind.Terminal() || attempt == o.MaxRetries-1 {
				return Completion{}, pe
			}
			lastErr = pe
			time.Sleep(openAIRetryWait(attempt, resp))
			continue
		}

		var result openaiResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			// Truncated response (connection dropped mid-stream) — retry
			lastErr = fmt.Errorf("unmarshal openai response: %w", err)
			if attempt < o.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, lastErr
		}

		if result.Error != nil {
			// A 200 carrying an error envelope — common from
			// OpenAI-compatible proxies. Classify it the same way so a
			// retired model surfaced this way still gets remediation.
			return Completion{}, httpProviderError(o.identity(), resp.StatusCode, result.Error.Message, url)
		}

		if len(result.Choices) == 0 {
			return Completion{MaxTokens: maxTokens}, nil
		}

		text := strings.TrimSpace(result.Choices[0].Message.Content)

		var finish struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		_ = json.Unmarshal(respBody, &finish)
		atLimit := len(finish.Choices) > 0 && finish.Choices[0].FinishReason == "length"

		// Strip thinking/reasoning blocks (DeepSeek-R1, GPT-OSS, etc.). A
		// block cut off at the budget before its </think> is all reasoning
		// and no answer.
		if idx := strings.Index(text, "</think>"); idx >= 0 {
			text = strings.TrimSpace(text[idx+len("</think>"):])
		} else if atLimit && strings.HasPrefix(text, "<think>") {
			text = ""
		}

		// A reasoning model can spend the whole output budget thinking and
		// return no answer. Retry once with a larger budget; if that is not
		// enough either, say so rather than pass "" on as an answer, which
		// reads as "memory has nothing".
		if text == "" && atLimit {
			if maxTokens < reasoningRetryTokens {
				return o.callBudget(prompt, jsonMode, reasoningRetryTokens)
			}
			return Completion{}, fmt.Errorf("%s model %s used its whole %d-token output budget (a reasoning model can spend it all on reasoning): %w",
				o.identity().provider, o.Model, maxTokens, ErrOutputBudgetExhausted)
		}

		return Completion{Text: text, Truncated: atLimit, MaxTokens: maxTokens}, nil
	}
	return Completion{}, fmt.Errorf("%s API call failed after %d attempts: %w", o.identity().provider, o.MaxRetries, lastErr)
}

// openAIRetryWait computes the backoff for a retryable response.
// Exponential by attempt, with a floor and ceiling for 429s and respect
// for a server-supplied Retry-After.
func openAIRetryWait(attempt int, resp *http.Response) time.Duration {
	wait := time.Duration(1<<uint(attempt)) * time.Second
	if resp.StatusCode != 429 {
		return wait
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := time.ParseDuration(ra + "s"); err == nil && secs > wait {
			wait = secs
		}
	}
	if wait < 5*time.Second {
		wait = 5 * time.Second
	}
	if wait > 60*time.Second {
		wait = 60 * time.Second
	}
	return wait
}
