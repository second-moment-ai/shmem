package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/shared/constant"
)

// newTestAnthropic points an AnthropicLLM at a fake Messages API.
func newTestAnthropic(t *testing.T, srvURL string, maxTokens int, role Role) *AnthropicLLM {
	t.Helper()
	a := &AnthropicLLM{
		Model:      "claude-test",
		MaxTokens:  maxTokens,
		MaxRetries: 1,
		Provider:   "anthropic",
		Role:       role,
		client: anthropic.NewClient(
			option.WithBaseURL(srvURL),
			option.WithAPIKey("test-key"),
			option.WithMaxRetries(0),
		),
	}
	a.BaseLLM = BaseLLM{Call: a.call, SummaryChunkSize: 25, SummaryTruncate: 200}
	return a
}

// anthropicServer answers every request with one message whose content is
// a thinking block followed by text, stopping for stopReason. It records
// the max_tokens each request sent.
func anthropicServer(t *testing.T, text, stopReason string, sentBudget *int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxTokens int64 `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if sentBudget != nil {
			*sentBudget = req.MaxTokens
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{
			"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-test",
			"content": [
				{"type": "thinking", "thinking": "Let me work through this.", "signature": "sig"},
				{"type": "text", "text": %q}
			],
			"stop_reason": %q, "stop_sequence": null,
			"usage": {"input_tokens": 10, "output_tokens": 20}
		}`, text, stopReason)
	}))
}

func TestAnthropic_MaxTokensReturnsTruncatedError(t *testing.T) {
	var sent int64
	srv := anthropicServer(t, "The deploy failed because the", "max_tokens", &sent)
	defer srv.Close()

	a := newTestAnthropic(t, srv.URL, 2048, RoleQA)
	got, err := a.Generate("q")
	if got != "" {
		t.Errorf("Generate returned text %q alongside a truncation; want empty", got)
	}
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("want ErrTruncated, got %v", err)
	}
	var te *TruncatedError
	if !errors.As(err, &te) {
		t.Fatalf("want *TruncatedError, got %T", err)
	}
	if te.Partial != "The deploy failed because the" {
		t.Errorf("Partial = %q", te.Partial)
	}
	if te.MaxTokens != 2048 || te.Reason != "max_tokens" || te.Provider != "anthropic" {
		t.Errorf("TruncatedError = %+v", te)
	}
	if sent != 2048 {
		t.Errorf("request max_tokens = %d, want 2048", sent)
	}
	// Partial text is not empty, so this is not "no answer at all".
	if errors.Is(err, ErrOutputBudgetExhausted) {
		t.Errorf("a partial answer should not match ErrOutputBudgetExhausted")
	}
	// The QA slot's message names the knob to turn.
	if !strings.Contains(err.Error(), EnvQAMaxTokens) {
		t.Errorf("QA truncation message should name %s:\n%s", EnvQAMaxTokens, err)
	}
}

func TestAnthropic_ThinkingOnlyAtLimitMatchesBudgetExhausted(t *testing.T) {
	srv := anthropicServer(t, "", "max_tokens", nil)
	defer srv.Close()

	_, err := newTestAnthropic(t, srv.URL, 512, RoleRouting).Generate("q")
	if !errors.Is(err, ErrTruncated) || !errors.Is(err, ErrOutputBudgetExhausted) {
		t.Fatalf("want ErrTruncated and ErrOutputBudgetExhausted, got %v", err)
	}
	if strings.Contains(err.Error(), EnvQAMaxTokens) {
		t.Errorf("routing-slot message should not point at the QA budget:\n%s", err)
	}
}

func TestAnthropic_ContextWindowExceededIsTruncation(t *testing.T) {
	srv := anthropicServer(t, "partial", "model_context_window_exceeded", nil)
	defer srv.Close()

	_, err := newTestAnthropic(t, srv.URL, 2048, RoleQA).Generate("q")
	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("want ErrTruncated, got %v", err)
	}
	if !strings.Contains(err.Error(), "context window") {
		t.Errorf("message should say the context window ran out:\n%s", err)
	}
}

func TestAnthropic_EndTurnReturnsText(t *testing.T) {
	srv := anthropicServer(t, "  complete answer  ", "end_turn", nil)
	defer srv.Close()

	got, err := newTestAnthropic(t, srv.URL, 2048, RoleQA).Generate("q")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "complete answer" {
		t.Errorf("got %q", got)
	}
}

// The structured helpers parse and bounds-check their output, so a
// truncated response is still usable there and keeps working as before.
func TestBaseLLM_StructuredHelpersAcceptTruncation(t *testing.T) {
	srv := anthropicServer(t, "2", "max_tokens", nil)
	defer srv.Close()

	a := newTestAnthropic(t, srv.URL, 512, RoleRouting)
	idx, err := a.FindClosest("q", []string{"a", "b", "c"})
	if err != nil || idx != 2 {
		t.Errorf("FindClosest = %d, %v; want 2, nil", idx, err)
	}
	if _, err := a.GenerateSummary([]string{"x", "y"}); err != nil {
		t.Errorf("GenerateSummary: %v", err)
	}
}

func TestAcceptTruncated(t *testing.T) {
	te := &TruncatedError{Provider: "p", Model: "m", Reason: "length", Partial: "half"}
	got, err := AcceptTruncated("", fmt.Errorf("wrapped: %w", te))
	if err != nil || got != "half" {
		t.Errorf("AcceptTruncated(truncation) = %q, %v; want half, nil", got, err)
	}
	other := errors.New("boom")
	if _, err := AcceptTruncated("", other); err != other {
		t.Errorf("AcceptTruncated should pass other errors through, got %v", err)
	}
	if got, err := AcceptTruncated("ok", nil); got != "ok" || err != nil {
		t.Errorf("AcceptTruncated(ok) = %q, %v", got, err)
	}
}

func TestOpenAILLM_PartialAnswerAtLengthLimitErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"The answer is"},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	o, _ := NewOpenAILLM("some-model", srv.URL, "sk-test", 100)
	_, err := o.Generate("q")
	var te *TruncatedError
	if !errors.As(err, &te) || te.Partial != "The answer is" || te.MaxTokens != 100 {
		t.Fatalf("want *TruncatedError with the partial answer, got %v", err)
	}
	if calls != 1 {
		t.Errorf("a partial answer should not trigger the empty-answer retry; calls = %d", calls)
	}
}

func TestGeminiLLM_MaxTokensFinishReasonErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body, partial string
	}{
		{"partial text", `{"candidates":[{"content":{"parts":[{"text":"The answer is"}]},"finishReason":"MAX_TOKENS"}]}`, "The answer is"},
		{"no parts (all thinking)", `{"candidates":[{"content":{},"finishReason":"MAX_TOKENS"}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			g, _ := NewGeminiLLM("test-model", "test-key", 100)
			g.BaseURL = srv.URL
			_, err := g.Generate("q")
			var te *TruncatedError
			if !errors.As(err, &te) || te.Partial != tc.partial {
				t.Fatalf("want *TruncatedError{Partial: %q}, got %v", tc.partial, err)
			}
		})
	}
}

func TestGeminiLLM_StopFinishReasonReturnsText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}]}`))
	}))
	defer srv.Close()

	g, _ := NewGeminiLLM("test-model", "test-key", 100)
	g.BaseURL = srv.URL
	if got, err := g.Generate("q"); err != nil || got != "done" {
		t.Errorf("Generate = %q, %v", got, err)
	}
}

func TestOllamaLLM_LengthDoneReasonErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/tags") {
			_, _ = w.Write([]byte(`{"models":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"response":"The answer is","done":true,"done_reason":"length"}`))
	}))
	defer srv.Close()

	_, err := NewOllamaLLM("test-model", srv.URL).Generate("q")
	var te *TruncatedError
	if !errors.As(err, &te) || te.Partial != "The answer is" {
		t.Fatalf("want *TruncatedError with the partial answer, got %v", err)
	}
}

func TestQAMaxTokens(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv(EnvQAMaxTokens, "")
		if got := QAMaxTokens(); got != DefaultQAMaxTokens {
			t.Errorf("got %d, want %d", got, DefaultQAMaxTokens)
		}
	})
	t.Run("override", func(t *testing.T) {
		t.Setenv(EnvQAMaxTokens, "12000")
		if got := QAMaxTokens(); got != 12000 {
			t.Errorf("got %d, want 12000", got)
		}
	})
	for _, bad := range []string{"abc", "0", "-5"} {
		t.Run("invalid "+bad, func(t *testing.T) {
			t.Setenv(EnvQAMaxTokens, bad)
			if got := QAMaxTokens(); got != DefaultQAMaxTokens {
				t.Errorf("got %d, want default %d", got, DefaultQAMaxTokens)
			}
		})
	}
}

// The QA client built from env gets the QA budget, not the routing one.
func TestNewQALLMFromEnv_UsesQABudget(t *testing.T) {
	for _, k := range append(append([]string{}, QAModelChain...), QAProviderChain...) {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("SHMEM_ANTHROPIC_KEY", "test-key")

	t.Setenv(EnvQAMaxTokens, "")
	l, err := NewQALLMFromEnv()
	if err != nil {
		t.Fatalf("NewQALLMFromEnv: %v", err)
	}
	if a, ok := l.(*AnthropicLLM); !ok || a.MaxTokens != DefaultQAMaxTokens {
		t.Errorf("got %T with MaxTokens %v, want *AnthropicLLM with %d", l, l, DefaultQAMaxTokens)
	}

	t.Setenv(EnvQAMaxTokens, "16000")
	l, _ = NewQALLMFromEnv()
	if a, ok := l.(*AnthropicLLM); !ok || a.MaxTokens != 16000 {
		t.Errorf("SHMEM_QA_MAX_TOKENS=16000 not applied: %+v", l)
	}
}

// The QA default must leave room for thinking, and must stay within what
// the Anthropic SDK accepts on a non-streaming request for every model it
// knows a limit for. A bump past that would break QA outright on those
// models, before any request is sent.
func TestDefaultQAMaxTokens_FitsNonStreamingLimits(t *testing.T) {
	if DefaultQAMaxTokens < 8192 {
		t.Errorf("DefaultQAMaxTokens = %d; models that always think need several thousand tokens", DefaultQAMaxTokens)
	}
	models := []string{DefaultAnthropicModel, "claude-opus-5-5", "claude-sonnet-5-5"}
	for m := range constant.ModelNonStreamingTokens {
		models = append(models, m)
	}
	for _, m := range models {
		if _, err := anthropic.CalculateNonStreamingTimeout(DefaultQAMaxTokens, anthropic.Model(m), nil); err != nil {
			t.Errorf("model %s: SDK refuses a non-streaming request at %d tokens: %v", m, DefaultQAMaxTokens, err)
		}
	}
}
