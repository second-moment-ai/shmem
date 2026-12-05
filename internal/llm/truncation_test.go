package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

// gemini-2.5 counts thinking against the limit, so a MAX_TOKENS stop can
// carry no parts. That is still a cut, not an empty memory.
func TestGeminiLLM_CompleteReportsMaxTokensStopWithNoParts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}]}`))
	}))
	defer srv.Close()

	g, _ := NewGeminiLLM("test-model", "test-key", 100)
	g.BaseURL = srv.URL
	c, err := g.Complete("q")
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if c.Text != "" || !c.Truncated {
		t.Errorf("got %+v, want empty text with Truncated=true", c)
	}
}

func TestAnthropicLLM_CompleteReportsMaxTokensStop(t *testing.T) {
	for _, tc := range []struct {
		stop string
		want bool
	}{{"max_tokens", true}, {"model_context_window_exceeded", true}, {"end_turn", false}} {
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

// The SDK refuses a non-streaming request whose max_tokens it expects to
// take over 10 minutes (about 21K tokens) unless a request timeout is set.
// A raised SHMEM_QA_MAX_TOKENS must not make every ask fail.
func TestAnthropicLLM_LargeMaxTokensNotRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("SHMEM_ANTHROPIC_KEY", "sk-ant-test")

	a, _ := NewAnthropicLLM("m", 64000)
	if c, err := a.Complete("q"); err != nil || c.Text != "ok" {
		t.Fatalf("Complete = %+v, %v; want ok", c, err)
	}
}

func TestOllamaLLM_CompleteReportsLengthStop(t *testing.T) {
	for _, tc := range []struct {
		done string
		want bool
	}{{"length", true}, {"stop", false}} {
		t.Run(tc.done, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/tags" {
					_, _ = w.Write([]byte(`{"models":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{"response":"the story so far","done":true,"done_reason":"` + tc.done + `"}`))
			}))
			defer srv.Close()

			c, err := NewOllamaLLM("m", srv.URL).Complete("q")
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if c.Text != "the story so far" || c.Truncated != tc.want {
				t.Errorf("got %+v, want text kept, Truncated=%v", c, tc.want)
			}
		})
	}
}

func TestCompletion_TruncationNote(t *testing.T) {
	if n := (Completion{Text: "x"}).TruncationNote(); n != "" {
		t.Errorf("untruncated: got %q, want no note", n)
	}
	if n := (Completion{Truncated: true, MaxTokens: 8192}).TruncationNote(); !strings.Contains(n, "8192-token output limit") || !strings.Contains(n, "SHMEM_QA_MAX_TOKENS") {
		t.Errorf("with a limit: got %q", n)
	}
	// Ollama sets no limit, so neither a 0-token figure nor a setting
	// that has no effect there.
	if n := (Completion{Truncated: true}).TruncationNote(); strings.Contains(n, "0-token") || strings.Contains(n, "SHMEM_QA_MAX_TOKENS") || !strings.Contains(n, "truncated") {
		t.Errorf("no limit: got %q", n)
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

// CompleteWithLimit sends its own max_tokens for that call only and
// reports it; Complete keeps the client's.
func TestAnthropicLLM_CompleteWithLimit(t *testing.T) {
	var sent []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, body.MaxTokens)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m",
			"content":[{"type":"text","text":"ok"}],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("SHMEM_ANTHROPIC_KEY", "sk-ant-test")

	a, _ := NewAnthropicLLM("m", 100)
	c, err := CompleteWithLimit(a, "q", 200)
	if err != nil || c.MaxTokens != 200 {
		t.Fatalf("CompleteWithLimit = %+v, %v; want MaxTokens 200", c, err)
	}
	if c, err := a.Complete("q"); err != nil || c.MaxTokens != 100 {
		t.Fatalf("Complete after = %+v, %v; want MaxTokens 100", c, err)
	}
	if len(sent) != 2 || sent[0] != 200 || sent[1] != 100 {
		t.Fatalf("max_tokens sent %v, want [200 100]", sent)
	}
	// A client without per-call limits takes its ordinary path.
	if _, err := CompleteWithLimit(NewMockLLM(), "q", 200); err != ErrNotSupported {
		t.Fatalf("mock: %v, want ErrNotSupported", err)
	}
}
