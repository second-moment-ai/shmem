package benchmarks

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChatUsage(t *testing.T) {
	body := `{"model":"vendor/some-model","choices":[{"finish_reason":"length"}],
	  "usage":{"prompt_tokens":1000,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":200}}}`
	model, stop, u, ok := chatUsage([]byte(body))
	if !ok || model != "vendor/some-model" || stop != "max_tokens" || u.InputTokens != 800 || u.CacheReadTokens != 200 || u.OutputTokens != 50 {
		t.Fatalf("%v %q %q %+v", ok, model, stop, u)
	}
	if _, _, _, ok := chatUsage([]byte(`{"error":{"message":"x"}}`)); ok {
		t.Fatal("an error body read as usage")
	}
}

func TestUsageMeterChatCompletions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"model":"vendor/some-model","choices":[{"finish_reason":"stop","message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`))
	}))
	defer srv.Close()
	calls := filepath.Join(t.TempDir(), "calls.jsonl")
	m := &usageMeter{base: http.DefaultTransport, label: "t", calls: calls, by: map[string]*usageTotals{}}
	for _, path := range []string{"/api/v1/chat/completions", "/v1/other"} {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader("{}"))
		resp, err := m.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one metered call, got %d", len(lines))
	}
	var c map[string]any
	json.Unmarshal([]byte(lines[0]), &c)
	if c["model"] != "vendor/some-model" || c["input_tokens"] != float64(10) || c["output_tokens"] != float64(3) || c["stop_reason"] != "stop" {
		t.Fatalf("call %v", c)
	}
	if u := m.by["vendor/some-model"]; u == nil || u.Calls != 1 {
		t.Fatalf("totals %+v", m.by)
	}
}
