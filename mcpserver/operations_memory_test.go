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

// A browser session's memory writes pass the same cross-site check as
// every other write.
func TestHTTPMemoryWriteBySession(t *testing.T) {
	w := newFactAPIWorld(t)
	SetAPIAuth(fakeSession{users: w.users})
	t.Cleanup(func() { SetAPIAuth(nil) })
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories", map[string]string{"Cookie": "session=alice"}, `{"content":"from a page"}`); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("session add without %s: %d %v", RequestHeader, code, out)
	}
	code, out := apiCall(t, "POST", w.srv+"/v1/memories", map[string]string{"Cookie": "session=alice", RequestHeader: "1"}, `{"content":"from a page"}`)
	if res, _ := out["result"].(string); code != 200 || !strings.Contains(res, "Memory stored") {
		t.Errorf("session add with %s: %d %v", RequestHeader, code, out)
	}
}

// A read served on POST (ask, recall) still runs, and spends, under the
// session that sent it, so a session's POST gets the cross-site check
// whatever the operation's kind; a GET read doesn't.
func TestHTTPSessionPostReadsNeedTheCheck(t *testing.T) {
	w := newFactAPIWorld(t)
	SetAPIAuth(fakeSession{users: w.users})
	t.Cleanup(func() { SetAPIAuth(nil) })
	session := map[string]string{"Cookie": "session=alice", "Content-Type": "text/plain"}
	for _, path := range []string{"/v1/ask", "/v1/recall"} {
		if code, out := apiCall(t, "POST", w.srv+path, session, `{"question":"x","query":"x"}`); code != 403 || errCode(out) != "forbidden" {
			t.Errorf("session POST %s without %s: %d %v, want 403", path, RequestHeader, code, out)
		}
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/recall", map[string]string{"Cookie": "session=alice", RequestHeader: "1"}, `{"query":"deploy"}`); code != 200 {
		t.Errorf("session POST /v1/recall with %s: %d %v", RequestHeader, code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/stats", map[string]string{"Cookie": "session=alice"}, ""); code != 200 {
		t.Errorf("session GET /v1/stats: %d %v, want no check on a GET", code, out)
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
