package mcpserver

import (
	"encoding/json"
	"github.com/second-moment-ai/shmem/internal/types"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// The memory operations over HTTP: the same results the tools give,
// with input errors as invalid and a grant that doesn't cover the ask as
// forbidden.
func TestHTTPMemoryOperations(t *testing.T) {
	w := newFactAPIWorld(t)
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	alice := map[string]string{"Authorization": "Bearer alice-token", "Content-Type": "application/json"}
	bob := map[string]string{"Authorization": "Bearer bob-token", "Content-Type": "application/json"}

	code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, `{"content":"the canary runs every ten minutes"}`)
	if res, _ := out["result"].(string); code != 200 || !strings.Contains(res, "Memory stored") {
		t.Fatalf("add: %d %v", code, out)
	}
	// Keys under shmem_ are shmem's own: the API refuses them, a
	// dedup_key or not (sync replicates through its own MCP tools).
	for _, body := range []string{
		`{"content":"a spoofed read","metadata":{"shmem_kind":"read"}}`,
		`{"content":"a spoofed read","dedup_key":"k1","metadata":{"shmem_kind":"read"}}`,
	} {
		if code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, body); code != 400 || errCode(out) != "invalid" {
			t.Errorf("add %s: %d %v, want invalid", body, code, out)
		}
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, `{"content":"   "}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("add empty: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, `{"content":"x","id":"not-an-id"}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("add with a bad id: %d %v", code, out)
	}

	code, out = apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"canary"}`)
	if res, _ := out["result"].(string); code != 200 || !strings.Contains(res, "canary") {
		t.Errorf("recall: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"canary","since":"whenever"}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("recall with a bad since: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"canary","metadata":{"branch":3}}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("recall with a bad metadata filter: %d %v", code, out)
	}

	code, out = apiCall(t, "POST", w.srv+"/v1/ask", alice, `{"question":"how often does the canary run?"}`)
	if ans, _ := out["answer"].(string); code != 200 || !strings.Contains(ans, "limiter reset") {
		t.Errorf("ask: %d %v", code, out)
	}
	if cites, _ := out["citations"].([]any); len(cites) == 0 {
		t.Errorf("ask without citations: %v", out)
	}
	if _, leaked := out["Text"]; leaked {
		t.Errorf("ask's text rendering leaked into the API: %v", out)
	}

	code, out = apiCall(t, "GET", w.srv+"/v1/stats", alice, "")
	if res, _ := out["result"].(string); code != 200 || res == "" {
		t.Errorf("stats: %d %v", code, out)
	}
	code, out = apiCall(t, "GET", w.srv+"/v1/sources", alice, "")
	if res, _ := out["result"].(string); code != 200 || !strings.Contains(strings.ToLower(res), "user") {
		t.Errorf("sources: %d %v", code, out)
	}
	// Statistics cover the owner's whole store, so a reader of one shared
	// project can't have them.
	if code, out := apiCall(t, "GET", w.srv+"/v1/stats?project=alice/team", bob, ""); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("stats of a project shared with bob: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/sources?project=alice/team", bob, ""); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("sources of a project shared with bob: %d %v", code, out)
	}
	// Writing takes a write grant: bob only reads alice's team project.
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories", bob, `{"content":"bob was here","project":"alice/team"}`); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("bob adding to a project he reads: %d %v", code, out)
	}

	if code, out := apiCall(t, "POST", w.srv+"/v1/memories/delete", alice, `{"fact_ids":[]}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("delete nothing: %d %v", code, out)
	}
	code, out = apiCall(t, "POST", w.srv+"/v1/memories/delete", alice, `{"fact_ids":["`+w.kept+`"]}`)
	if res, _ := out["result"].(string); code != 200 || res == "" {
		t.Errorf("delete: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/facts/"+w.kept, alice, ""); code != 404 {
		t.Errorf("the deleted fact: %d %v", code, out)
	}
}

// A memory write and a read served on POST work by bearer token, the only
// credential the API takes; a browser cookie is never one.
func TestHTTPMemoryWriteByBearer(t *testing.T) {
	w := newFactAPIWorld(t)
	alice := map[string]string{"Authorization": "Bearer alice-token"}
	code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, `{"content":"from a page"}`)
	if res, _ := out["result"].(string); code != 200 || !strings.Contains(res, "Memory stored") {
		t.Errorf("add: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"deploy"}`); code != 200 {
		t.Errorf("recall: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories", map[string]string{"Cookie": "session=alice"}, `{"content":"x"}`); code != 401 {
		t.Errorf("add with only a cookie: %d %v, want 401", code, out)
	}
}

// A fact at the size limit is stored over HTTP as over MCP, however much
// JSON escaping grows its body; one byte over is refused by the fact
// size check, not the body cap.
func TestHTTPMemoryAtTheSizeLimit(t *testing.T) {
	w := newFactAPIWorld(t)
	alice := map[string]string{"Authorization": "Bearer alice-token"}
	body := func(n int) string {
		b, _ := json.Marshal(map[string]string{"content": strings.Repeat("\"\n", n/2)})
		return string(b)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, body(types.MaxFactSize)); code != 200 {
		t.Errorf("a fact at the limit, escaped to %d body bytes: %d %v", len(body(types.MaxFactSize)), code, out)
	}
	code, out := apiCall(t, "POST", w.srv+"/v1/memories", alice, body(types.MaxFactSize+2))
	if msg, _ := out["error"].(map[string]any)["message"].(string); code != 400 || !strings.Contains(msg, "too large") || strings.Contains(msg, "request body") {
		t.Errorf("a fact over the limit: %d %v, want the fact size refusal", code, out)
	}
}
