package llm

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A QA answer that stops at the output-token limit must say so: before
// Complete, every provider returned the cut-off text as if it were a
// finished answer.

func TestOpenAILLM_CompleteReportsLengthStop(t *testing.T) {
	for _, tc := range []struct {
		finish string
		want   bool
	}{{"length", true}, {"stop", false}} {
		t.Run(tc.finish, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"the story so far"},"finish_reason":"` + tc.finish + `"}]}`))
			}))
			defer srv.Close()

			o, _ := NewOpenAILLM("any", srv.URL, "sk-test", 100)
			c, err := o.Complete("q")
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if c.Text != "the story so far" || c.Truncated != tc.want || c.MaxTokens != 100 {
				t.Errorf("got %+v, want text kept, Truncated=%v, MaxTokens=100", c, tc.want)
			}
		})
	}
}

func TestGeminiLLM_CompleteReportsMaxTokensStop(t *testing.T) {
	for _, tc := range []struct {
		finish string
		want   bool
	}{{"MAX_TOKENS", true}, {"STOP", false}} {
		t.Run(tc.finish, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"the story so far"}]},"finishReason":"` + tc.finish + `"}]}`))
			}))
			defer srv.Close()

			g, _ := NewGeminiLLM("test-model", "test-key", 100)
			g.BaseURL = srv.URL
			c, err := g.Complete("q")
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if c.Text != "the story so far" || c.Truncated != tc.want || c.MaxTokens != 100 {
				t.Errorf("got %+v, want text kept, Truncated=%v, MaxTokens=100", c, tc.want)
			}
		})
	}
}

func TestAnthropicLLM_CompleteReportsMaxTokensStop(t *testing.T) {
	for _, tc := range []struct {
		stop string
		want bool
	}{{"max_tokens", true}, {"end_turn", false}} {
		t.Run(tc.stop, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m",
					"content":[{"type":"text","text":"the story so far"}],
					"stop_reason":"` + tc.stop + `","usage":{"input_tokens":1,"output_tokens":1}}`))
			}))
			defer srv.Close()
			t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
			t.Setenv("SHMEM_ANTHROPIC_KEY", "sk-ant-test")

			a, err := NewAnthropicLLM("m", 100)
			if err != nil {
				t.Fatalf("NewAnthropicLLM: %v", err)
			}
			c, err := a.Complete("q")
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if c.Text != "the story so far" || c.Truncated != tc.want || c.MaxTokens != 100 {
				t.Errorf("got %+v, want text kept, Truncated=%v, MaxTokens=100", c, tc.want)
			}
		})
	}
}

func TestQAMaxTokens(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int
	}{
		{"", DefaultQAMaxTokens},
		{"16000", 16000},
		{" 4096 ", 4096},
		{"0", DefaultQAMaxTokens},
		{"lots", DefaultQAMaxTokens},
	} {
		t.Setenv("SHMEM_QA_MAX_TOKENS", tc.env)
		if got := QAMaxTokens(); got != tc.want {
			t.Errorf("SHMEM_QA_MAX_TOKENS=%q: got %d, want %d", tc.env, got, tc.want)
		}
	}
}
