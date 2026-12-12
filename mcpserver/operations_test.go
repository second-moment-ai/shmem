package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/ops"
)

// Every MCP tool runs operations, is MCP-only for a stated reason, or is
// waiting to move onto operations; and every operation is run by a tool,
// so the HTTP API and MCP offer the same set.
func TestOperationParity(t *testing.T) {
	res, err := localSession(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]bool{}
	for _, tl := range res.Tools {
		tools[tl.Name] = true
		n := 0
		if _, ok := toolOperations[tl.Name]; ok {
			n++
		}
		if _, ok := mcpOnlyTools[tl.Name]; ok {
			n++
		}
		if slices.Contains(toolsToMigrate, tl.Name) {
			n++
		}
		if n != 1 {
			t.Errorf("tool %s is in %d of toolOperations, mcpOnlyTools and toolsToMigrate; want exactly 1", tl.Name, n)
		}
	}
	for _, name := range toolsToMigrate {
		if !tools[name] {
			t.Errorf("toolsToMigrate names %s, which isn't a tool", name)
		}
	}
	for name := range mcpOnlyTools {
		if !tools[name] {
			t.Errorf("mcpOnlyTools names %s, which isn't a tool", name)
		}
	}
	ran := map[string]bool{}
	for tool, names := range toolOperations {
		if !tools[tool] {
			t.Errorf("toolOperations names %s, which isn't a tool", tool)
		}
		for _, n := range names {
			ran[n] = true
		}
	}
	registered := map[string]bool{}
	for _, op := range operations.All() {
		info := op.Describe()
		registered[info.Name] = true
		if !ran[info.Name] {
			t.Errorf("operation %s is run by no MCP tool", info.Name)
		}
		if !strings.HasPrefix(info.HTTP.Path, "/v1/") || info.HTTP.Method == "" {
			t.Errorf("operation %s has no /v1 route: %+v", info.Name, info.HTTP)
		}
		// A read is a GET, or a POST when its query is a structured body
		// a URL can't carry (ask, recall); never another method.
		if info.Kind == ops.Read && info.HTTP.Method != http.MethodGet && info.HTTP.Method != http.MethodPost {
			t.Errorf("read operation %s is served on %s, want GET or POST", info.Name, info.HTTP.Method)
		}
		if info.Kind == ops.Write && info.HTTP.Method == http.MethodGet {
			t.Errorf("write operation %s is served on GET", info.Name)
		}
	}
	for name := range ran {
		if !registered[name] {
			t.Errorf("toolOperations names operation %s, which isn't registered", name)
		}
	}
}

func apiCall(t *testing.T, method, url string, header map[string]string, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func errCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

// The HTTP API serves every operation the same way: bearer or session,
// coded errors, and a cross-site check on a session's writes.
func TestHTTPOperations(t *testing.T) {
	w := newFactAPIWorld(t)
	SetAPIAuth(fakeSession{users: w.users})
	t.Cleanup(func() { SetAPIAuth(nil) })
	bob := map[string]string{"Authorization": "Bearer bob-token"}
	bobSession := map[string]string{"Cookie": "session=bob"}

	if code, out := apiCall(t, "GET", w.srv+"/v1/account", bob, ""); code != 200 || out["account"] != "bob" {
		t.Errorf("account: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/account", bobSession, ""); code != 200 || out["account"] != "bob" {
		t.Errorf("account by session: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/account", nil, ""); code != 401 {
		t.Errorf("account without credentials: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/facts/"+w.kept, bob, ""); code != 404 || errCode(out) != "not_found" {
		t.Errorf("a fact not shared: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/nominations/n-0000", bob, ""); code != 404 || errCode(out) != "not_found" {
		t.Errorf("an unknown nomination: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/shares/log?since=whenever", bob, ""); code != 400 || errCode(out) != "invalid" {
		t.Errorf("a bad since: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/shares/log?since=7d", map[string]string{"Authorization": "Bearer alice-token"}, ""); code != 200 || out["log"] == nil {
		t.Errorf("alice's share log: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/no/such/thing", bob, ""); code != 404 || errCode(out) != "not_found" {
		t.Errorf("an unknown route: %d %v", code, out)
	}

	// A write by session needs the request header; by bearer it doesn't.
	// Past the check, discarding an unknown nomination is a 404.
	discard := w.srv + "/v1/nominations/n-0000/discard"
	if code, out := apiCall(t, "POST", discard, bobSession, ""); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("session write without %s: %d %v", RequestHeader, code, out)
	}
	withHeader := map[string]string{"Cookie": "session=bob", RequestHeader: "1"}
	if code, out := apiCall(t, "POST", discard, withHeader, ""); code != 404 {
		t.Errorf("session write with %s: %d %v, want past the check", RequestHeader, code, out)
	}
	withHeader["Origin"] = "https://evil.example"
	if code, out := apiCall(t, "POST", discard, withHeader, ""); code != 403 {
		t.Errorf("session write from another origin: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", discard, bob, ""); code != 404 {
		t.Errorf("bearer write: %d %v, want past the check", code, out)
	}
	if code, out := apiCall(t, "POST", discard, bob, `{"unknown":1}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("a body with an unknown field: %d %v", code, out)
	}
}

func TestDecodeInput(t *testing.T) {
	type in struct {
		ID    string `path:"id" json:"id"`
		Since string `query:"since" json:"since"`
		All   bool   `query:"all" json:"all"`
		Note  string `json:"note"`
	}
	mux := http.NewServeMux()
	var got in
	var err error
	mux.HandleFunc("POST /x/{id}", func(_ http.ResponseWriter, r *http.Request) { err = decodeInput(r, &got) })
	req := httptest.NewRequest("POST", "/x/n-1?since=7d&all=true", strings.NewReader(`{"note":"hi","id":"from-body"}`))
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if err != nil || got != (in{ID: "n-1", Since: "7d", All: true, Note: "hi"}) {
		t.Errorf("decoded %+v, %v; the path wins over the body", got, err)
	}
	req = httptest.NewRequest("POST", "/x/n-1?all=maybe", nil)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if err == nil {
		t.Error("a non-boolean all decoded")
	}
}
