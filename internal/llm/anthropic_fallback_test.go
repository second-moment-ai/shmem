package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// fakeMessages serves /v1/messages, answering with status and body for
// requests naming a model in refuse, and with a short reply otherwise. It
// records the model of every request.
func fakeMessages(t *testing.T, refuse map[string]bool, status int, body string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		seen = append(seen, req.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if refuse[req.Model] {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"`+req.Model+`","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func fakeAnthropicLLM(srv *httptest.Server, model, fallback string) *AnthropicLLM {
	a := &AnthropicLLM{
		Model:         model,
		MaxTokens:     16,
		MaxRetries:    3,
		Provider:      "bedrock",
		fallbackModel: fallback,
		client: anthropic.NewClient(
			option.WithBaseURL(srv.URL),
			option.WithAPIKey("test"),
			option.WithMaxRetries(0),
		),
	}
	a.BaseLLM = BaseLLM{Call: a.call}
	return a
}

func TestAnthropicLLM_FallsBackOnceWhenModelRefused(t *testing.T) {
	const newer, older = "us.anthropic.claude-haiku-9-9", "us.anthropic.claude-haiku-8-8"
	srv, seen := fakeMessages(t, map[string]bool{newer: true}, 403,
		`{"type":"error","error":{"type":"permission_error","message":"You don't have access to the model with the specified model ID."}}`)
	a := fakeAnthropicLLM(srv, newer, older)

	for i := range 2 {
		got, err := a.Generate("hi")
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if got != "OK" {
			t.Fatalf("call %d = %q, want OK", i, got)
		}
	}
	want := []string{newer, older, older}
	if got := seen(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("models requested = %v, want %v (one refusal, then the fallback for good)", got, want)
	}
}

func TestAnthropicLLM_NoFallbackOnBadCredentials(t *testing.T) {
	const newer, older = "us.anthropic.claude-haiku-9-9", "us.anthropic.claude-haiku-8-8"
	srv, seen := fakeMessages(t, map[string]bool{newer: true, older: true}, 401,
		`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	a := fakeAnthropicLLM(srv, newer, older)

	if _, err := a.Generate("hi"); err == nil {
		t.Fatal("want the credential error")
	}
	if got := seen(); len(got) != 1 || got[0] != newer {
		t.Errorf("models requested = %v, want only %s: a bad key is not the model's fault", got, newer)
	}
}

func TestAnthropicLLM_NoFallbackWithoutOne(t *testing.T) {
	const chosen = "us.anthropic.claude-haiku-9-9"
	srv, seen := fakeMessages(t, map[string]bool{chosen: true}, 404,
		`{"type":"error","error":{"type":"not_found_error","message":"model: us.anthropic.claude-haiku-9-9"}}`)
	a := fakeAnthropicLLM(srv, chosen, "")

	if _, err := a.Generate("hi"); err == nil {
		t.Fatal("want the model error")
	}
	if got := seen(); len(got) != 1 {
		t.Errorf("models requested = %v, want a single attempt", got)
	}
}
