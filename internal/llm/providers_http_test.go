package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// HTTP provider tests use httptest.NewServer to stand in for the
// remote API. They verify:
//   (a) the request body shape the provider sends matches what
//       the canonical API documents (regression catch if a future
//       refactor breaks the wire contract)
//   (b) responses in the canonical JSON shape are parsed correctly
//       (regression catch for response-struct changes)
//   (c) the Caller wired into BaseLLM round-trips through HTTP
//       and back into BaseLLM's prompt-formatting layer
//
// Together with base_test.go (the BaseLLM logic) these cover
// every provider end-to-end without touching the real APIs.

// ---- Ollama ----

func TestOllamaLLM_CallHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Health-check path: /api/tags. checkHealth() hits this
		// before the first /api/generate call; if it fails the
		// real error wraps a "cannot reach Ollama" message.
		if strings.HasSuffix(r.URL.Path, "/api/tags") {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"models":[]}`))
			return
		}
		// /api/generate: parse the request, return a canned response.
		var req ollamaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("malformed request body: %v", err)
			http.Error(w, "bad req", 400)
			return
		}
		if req.Model != "test-model" {
			t.Errorf("request Model = %q, want test-model", req.Model)
		}
		if req.Prompt == "" {
			t.Errorf("request Prompt is empty")
		}
		if req.Stream {
			t.Errorf("Stream should be false (we want a single response, not SSE)")
		}
		_ = json.NewEncoder(w).Encode(ollamaResponse{Response: "  hello from ollama  "})
	}))
	defer srv.Close()

	o := NewOllamaLLM("test-model", srv.URL)
	got, err := o.Generate("does this round-trip?")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "hello from ollama" {
		t.Errorf("got %q, want trimmed canned response", got)
	}
}

// A 500 from Ollama must not retry forever and must not panic.
// MaxRetries=2 here so the test stays fast.
func TestOllamaLLM_CallServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/tags") {
			w.WriteHeader(200)
			return
		}
		http.Error(w, "internal error", 500)
	}))
	defer srv.Close()

	o := NewOllamaLLM("test-model", srv.URL)
	o.MaxRetries = 2 // keep test fast; we don't need to wait for the real retry budget
	_, err := o.Generate("trigger error")
	if err == nil {
		t.Fatal("expected error from 500 status, got nil")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error should mention the status code: %v", err)
	}
}

// JSON mode (set by SplitIntoGroups) must be reflected in the
// `format: "json"` field on the Ollama request.
func TestOllamaLLM_JSONModePassesThrough(t *testing.T) {
	var sawFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/tags") {
			w.WriteHeader(200)
			return
		}
		var req ollamaRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		sawFormat = req.Format
		_ = json.NewEncoder(w).Encode(ollamaResponse{Response: `{"groups":[[0]]}`})
	}))
	defer srv.Close()

	o := NewOllamaLLM("test-model", srv.URL)
	_, _ = o.SplitIntoGroups([]string{"a"}, 1)
	if sawFormat != "json" {
		t.Errorf("format = %q, want json", sawFormat)
	}
}

// ---- OpenAI ----

func TestOpenAILLM_CallHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify the Authorization header (most common deployment bug
		// is leaking it or forgetting it entirely).
		auth := r.Header.Get("Authorization")
		if auth != "Bearer sk-test" {
			t.Errorf("Authorization = %q, want Bearer sk-test", auth)
		}
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			t.Errorf("request path = %q, want .../chat/completions", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		var req openaiRequest
		_ = json.Unmarshal(body, &req)
		if req.Model != "gpt-4o-mini" {
			t.Errorf("Model = %q", req.Model)
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != "user" {
			t.Errorf("unexpected messages: %+v", req.Messages)
		}
		// Canonical OpenAI response shape.
		_ = json.NewEncoder(w).Encode(openaiResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{Content: "  hello from openai  "}},
			},
		})
	}))
	defer srv.Close()

	o, err := NewOpenAILLM("gpt-4o-mini", srv.URL, "sk-test", 100)
	if err != nil {
		t.Fatalf("NewOpenAILLM: %v", err)
	}
	got, err := o.Generate("ping")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "hello from openai" {
		t.Errorf("got %q, want trimmed canned response", got)
	}
}

// OpenAI's call path strips </think> reasoning blocks before
// returning text. This is the DeepSeek-R1 / GPT-OSS handling.
func TestOpenAILLM_StripsThinkBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(openaiResponse{
			Choices: []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}{
				{Message: struct {
					Content string `json:"content"`
				}{Content: "<think>noisy reasoning here</think>actual answer"}},
			},
		})
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("any", srv.URL, "sk-test", 100)
	got, _ := o.Generate("q")
	if got != "actual answer" {
		t.Errorf("got %q, want stripped 'actual answer'", got)
	}
}

// Insufficient-quota 429 is fatal (not retried). Other 429s do retry,
// but quota exhaustion should fail fast with a clear message.
func TestOpenAILLM_InsufficientQuotaIsFatal(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"insufficient_quota: you have exceeded your quota"}}`))
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("any", srv.URL, "sk-test", 100)
	o.MaxRetries = 6
	_, err := o.Generate("q")
	if err == nil {
		t.Fatal("expected error for quota exhaustion")
	}
	// Classification, not phrasing: the remediation text is allowed to
	// change, the "this is a quota problem" verdict is not.
	if pe := AsProviderError(err); pe == nil || pe.Kind != KindQuota {
		t.Errorf("want KindQuota, got %#v (%v)", pe, err)
	}
	if !strings.Contains(err.Error(), "quota") {
		t.Errorf("error should mention quota: %v", err)
	}
	if hits != 1 {
		t.Errorf("insufficient_quota must not retry; saw %d hits", hits)
	}
}

// Empty choices array on a 200 returns "" without an error — some
// providers return this when generation is filtered or empty.
func TestOpenAILLM_EmptyChoicesReturnsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("any", srv.URL, "sk-test", 100)
	got, err := o.Generate("q")
	if err != nil {
		t.Fatalf("empty choices should not error: %v", err)
	}
	if got != "" {
		t.Errorf("got %q, want empty string", got)
	}
}

// A reasoning model that spends its whole budget thinking returns empty
// content with finish_reason "length". The client retries once with a
// larger budget, and the answer from that retry is returned.
func TestOpenAILLM_EmptyContentAtLengthLimitRetriesLarger(t *testing.T) {
	var budgets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openaiRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		budgets = append(budgets, req.MaxTokens)
		if req.MaxTokens < reasoningRetryTokens {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"","reasoning":"Let me think..."},"finish_reason":"length"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"the answer"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("reasoner", srv.URL, "sk-test", 100)
	got, err := o.Generate("q")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got, "the answer") {
		t.Errorf("got %q, want the retry's answer", got)
	}
	if len(budgets) != 2 || budgets[0] != 100 || budgets[1] != reasoningRetryTokens {
		t.Errorf("budgets sent = %v, want [100 %d]", budgets, reasoningRetryTokens)
	}
}

// When even the larger budget produces no answer, that is an error, not an
// empty answer the caller would treat as "nothing found".
func TestOpenAILLM_EmptyContentAtLengthLimitErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"","reasoning":"Let me think..."},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("reasoner", srv.URL, "sk-test", 100)
	_, err := o.Generate("q")
	if !errors.Is(err, ErrOutputBudgetExhausted) {
		t.Fatalf("want ErrOutputBudgetExhausted, got %v", err)
	}
}

// Reasoning inline in content, cut off at the budget before </think>, is
// no answer either: it gets the same larger-budget retry.
func TestOpenAILLM_UnclosedThinkAtLengthLimitRetries(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<think>Let me consider each option"},"finish_reason":"length"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<think>done</think>the answer"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("reasoner", srv.URL, "sk-test", 100)
	got, err := o.Generate("q")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(got, "consider each option") || !strings.Contains(got, "the answer") {
		t.Errorf("got %q, want the retry's answer without the cut-off reasoning", got)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
}

// ---- Gemini ----

func TestGeminiLLM_CallHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Gemini puts the API key in the query string, not a header.
		// Pin that behavior — accidentally moving it to a header
		// would silently 401 against the real API.
		if r.URL.Query().Get("key") != "test-key" {
			t.Errorf("missing ?key=test-key in URL: %s", r.URL.String())
		}
		// Canonical response: candidates[0].content.parts[0].text.
		// Hand-rolled JSON because the response struct is anonymous-
		// nested and awkward to construct in code.
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"parts": [{"text": "  hello from gemini  "}]
				}
			}]
		}`))
	}))
	defer srv.Close()

	g, err := NewGeminiLLM("test-model", "test-key", 100)
	if err != nil {
		t.Fatalf("NewGeminiLLM: %v", err)
	}
	g.BaseURL = srv.URL // override the hardcoded Google endpoint
	got, err := g.Generate("ping")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "hello from gemini" {
		t.Errorf("got %q, want trimmed canned response", got)
	}
}

// Gemini also strips </think> blocks (some Gemini reasoning models
// emit them). Same canary as OpenAI's TestOpenAILLM_StripsThinkBlock.
func TestGeminiLLM_StripsThinkBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"candidates": [{
				"content": {
					"parts": [{"text": "<think>internal reasoning</think>final answer"}]
				}
			}]
		}`))
	}))
	defer srv.Close()

	g, _ := NewGeminiLLM("test-model", "test-key", 100)
	g.BaseURL = srv.URL
	got, _ := g.Generate("q")
	if got != "final answer" {
		t.Errorf("got %q, want stripped 'final answer'", got)
	}
}

// Empty candidates array returns "" (not an error), mirroring
// OpenAI's empty-choices behavior. Gemini sometimes returns this
// when generation is filtered by safety settings.
func TestGeminiLLM_EmptyCandidatesReturnsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"candidates":[]}`))
	}))
	defer srv.Close()

	g, _ := NewGeminiLLM("test-model", "test-key", 100)
	g.BaseURL = srv.URL
	got, err := g.Generate("q")
	if err != nil {
		t.Errorf("empty candidates should not error: %v", err)
	}
	if got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

// ---- OpenRouter ----

// OpenRouter is just OpenAI with a different base URL plus an HTTP
// transport that injects Referer + X-Title headers. The headers are
// the only provider-specific behavior beyond what OpenAI tests
// cover, so we test those in isolation via the RoundTrip method.
func TestOpenRouterTransport_InjectsHeaders(t *testing.T) {
	var sawReferer, sawTitle string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawReferer = r.Header.Get("HTTP-Referer")
		sawTitle = r.Header.Get("X-Title")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	defer srv.Close()

	transport := &openRouterTransport{base: http.DefaultTransport}
	client := &http.Client{Transport: transport}

	req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(""))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()

	if !strings.Contains(sawReferer, "second-moment-ai/shmem") {
		t.Errorf("HTTP-Referer = %q, want one mentioning the shmem repo", sawReferer)
	}
	if sawTitle != "shmem" {
		t.Errorf("X-Title = %q, want \"shmem\"", sawTitle)
	}
}
