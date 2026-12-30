package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The structured results the memory operations carry beside their text,
// and deleting by filter, for an account over HTTP.
func TestHTTPMemoryStructuredResults(t *testing.T) {
	w := newFactAPIWorld(t)
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	alice := map[string]string{"Authorization": "Bearer alice-token", "Content-Type": "application/json"}
	bob := map[string]string{"Authorization": "Bearer bob-token", "Content-Type": "application/json"}
	list := func(out map[string]any, key string) []any { l, _ := out[key].([]any); return l }

	code, out := apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"deploy release tag"}`)
	facts := list(out, "facts")
	if code != 200 || len(facts) == 0 || facts[0].(map[string]any)["id"] != w.shared {
		t.Fatalf("recall: %d %v; want the deploy fact first among facts", code, out)
	}
	if f := facts[0].(map[string]any); f["content"] != "the deploy runs from the release tag" || f["source"] != "user" || f["timestamp"] == nil {
		t.Errorf("recalled fact = %v", f)
	}
	// No query is the latest facts, newest first.
	code, out = apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"","max_facts":1}`)
	if facts := list(out, "facts"); code != 200 || len(facts) != 1 || facts[0].(map[string]any)["id"] != w.kept {
		t.Errorf("latest: %d %v; want only the newest fact", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":"x","project":"team","all_projects":true}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("recall of one project and all of them: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/ask", alice, `{"question":"x","project":"team","all_projects":true}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("ask of one project and all of them: %d %v", code, out)
	}
	code, out = apiCall(t, "POST", w.srv+"/v1/ask", alice, `{"question":"where does the deploy run from?","all_projects":true}`)
	if marked, _ := out["answer_marked"].(string); code != 200 || !strings.Contains(marked, "⟦1⟧") {
		t.Errorf("ask: %d %v; want the answer with its markers", code, out)
	}

	// Counts by author and by day are there when asked for.
	if code, out := apiCall(t, "GET", w.srv+"/v1/stats", alice, ""); code != 200 || out["facts"] != float64(2) || out["authors"] != nil || out["activity"] != nil {
		t.Errorf("plain stats: %d %v; want the fact count alone", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/stats?days=-1", alice, ""); code != 400 || errCode(out) != "invalid" {
		t.Errorf("stats over -1 days: %d %v", code, out)
	}
	code, out = apiCall(t, "GET", w.srv+"/v1/stats?days=30&authors=true", alice, "")
	if code != 200 || out["facts"] != float64(2) || len(list(out, "authors")) == 0 || len(list(out, "activity")) != 1 {
		t.Errorf("stats: %d %v; want 2 facts, their author, one active day", code, out)
	}
	code, out = apiCall(t, "GET", w.srv+"/v1/stats?project=team", alice, "")
	if code != 200 || out["facts"] != float64(1) {
		t.Errorf("stats of team: %d %v; want its 1 fact", code, out)
	}
	code, out = apiCall(t, "GET", w.srv+"/v1/stats?project=alice/team&days=30", alice, "")
	if code != 200 || out["facts"] != float64(1) || len(list(out, "activity")) != 1 {
		t.Errorf("stats of alice/team, asked by alice: %d %v; want its 1 fact", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/sources?project=alice/team", alice, ""); code != 200 || out["total"] != float64(1) {
		t.Errorf("sources of alice/team, asked by alice: %d %v; want its 1 fact", code, out)
	}
	code, out = apiCall(t, "GET", w.srv+"/v1/sources", alice, "")
	if src, _ := out["sources"].(map[string]any); code != 200 || out["total"] != float64(2) || src["user"] != float64(2) {
		t.Errorf("sources: %d %v", code, out)
	}

	code, out = apiCall(t, "GET", w.srv+"/v1/facts/"+w.shared, alice, "")
	if code != 200 || out["source"] != "user" || out["metadata"] == nil {
		t.Errorf("fact: %d %v; want its record", code, out)
	}
	// An agent previewing a fact isn't handed its metadata.
	if shown := call(t, w.alice, "share_show", map[string]any{"fact_id": w.shared}); strings.Contains(shown, `"metadata"`) {
		t.Errorf("share_show carries metadata: %s", shown)
	}

	// Deleting by filter: malformed filters, and another account's project.
	for _, body := range []string{
		`{"fact_ids":["` + w.kept + `"],"all":true,"project":"team"}`,
		`{"before":"2030-01-01","all":true,"project":"team"}`,
		`{"all":true}`,
		`{"before":"whenever"}`,
	} {
		if code, out := apiCall(t, "POST", w.srv+"/v1/memories/delete", alice, body); code != 400 || errCode(out) != "invalid" {
			t.Errorf("delete %s: %d %v, want invalid", body, code, out)
		}
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/memories/delete", bob, `{"all":true,"project":"alice/team"}`); code == 200 {
		t.Errorf("bob emptying a project he reads: %d %v", code, out)
	}
	code, out = apiCall(t, "POST", w.srv+"/v1/memories/delete", alice, `{"before":"2020-01-01"}`)
	if code != 200 || out["deleted"] != float64(0) || out["requested"] != float64(0) {
		t.Errorf("delete before any fact: %d %v", code, out)
	}
	// The account's own project named owner/name is the same project.
	code, out = apiCall(t, "POST", w.srv+"/v1/memories/delete", alice, `{"all":true,"project":"alice/team"}`)
	// The project's record of the share goes with its fact.
	if code != 200 || out["deleted"] != float64(2) || out["requested"] != float64(2) || len(list(out, "retracted_from")) != 1 {
		t.Errorf("delete all of team: %d %v; want the fact and its share record deleted, retracted from team", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/facts/"+w.shared, alice, ""); code != 404 {
		t.Errorf("the shared fact after emptying team: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/facts/"+w.kept, alice, ""); code != 200 {
		t.Errorf("a fact outside team after emptying it: %d %v", code, out)
	}
	code, out = apiCall(t, "POST", w.srv+"/v1/memories/delete", alice, `{"before":"2100-01-01"}`)
	if code != 200 || out["deleted"] != out["requested"] || out["deleted"] == float64(0) {
		t.Errorf("delete everything older: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/stats", alice, ""); code != 200 || out["facts"] != float64(0) {
		t.Errorf("stats after the deletes: %d %v", code, out)
	}
}

// Recall with a project: what it reaches for, and what a reader through
// a grant is told.
func TestHTTPRecallInProject(t *testing.T) {
	w := newFactAPIWorld(t)
	alice := map[string]string{"Authorization": "Bearer alice-token", "Content-Type": "application/json"}
	bob := map[string]string{"Authorization": "Bearer bob-token", "Content-Type": "application/json"}
	recalled := func(headers map[string]string, body string) []map[string]any {
		t.Helper()
		code, out := apiCall(t, "POST", w.srv+"/v1/recall", headers, body)
		if code != 200 {
			t.Fatalf("recall %s: %d %v", body, code, out)
		}
		l, _ := out["facts"].([]any)
		facts := make([]map[string]any, len(l))
		for i := range l {
			facts[i] = l[i].(map[string]any)
		}
		return facts
	}
	has := func(facts []map[string]any, id string) bool {
		for _, f := range facts {
			if f["id"] == id {
				return true
			}
		}
		return false
	}

	// A fact first kept in a project of alice's own, then shared to team,
	// and a dozen better matches for "canary" in another project.
	call(t, w.alice, "create_project", map[string]any{"name": "acq"})
	call(t, w.alice, "create_project", map[string]any{"name": "noise"})
	first := factIDIn(t, call(t, w.alice, "add_memory", map[string]any{
		"content": "the staging cluster rebuilds every tuesday night, and the canary build goes out the morning after", "project": "acq"}))
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{first}, "to": "team"})
	for i := 0; i < 12; i++ {
		call(t, w.alice, "add_memory", map[string]any{"content": "canary canary canary " + strings.Repeat("x", i+1), "project": "noise"})
	}

	// A match ranked below the cut in the whole store is still found in
	// its project.
	if facts := recalled(alice, `{"query":"canary","max_facts":3,"project":"team"}`); !has(facts, first) || len(facts) > 3 {
		t.Errorf("recall of canary in team = %v; want its one match, and no more than 3 facts", facts)
	}
	// The latest facts of a project, with newer ones elsewhere.
	if facts := recalled(alice, `{"query":"","max_facts":1,"project":"acq"}`); len(facts) != 1 || facts[0]["id"] != first {
		t.Errorf("latest in acq = %v; want its one fact", facts)
	}
	if facts := recalled(alice, `{"query":"","project":"team"}`); !has(facts, first) || !has(facts, w.shared) || len(facts) > 3 {
		t.Errorf("latest in team = %v; want its facts and none of noise's", facts)
	}
	// The latest facts stop at the token budget, as ranked ones do.
	if facts := recalled(alice, `{"query":"","max_facts":50,"token_budget":20}`); len(facts) == 0 || len(facts) > 4 {
		t.Errorf("latest within 20 tokens = %d facts; want a few", len(facts))
	}
	// An agent's earlier reads of memory aren't among the latest facts,
	// unless the filter asks for them.
	read := types.Fact{ID: types.NewFactID(), Content: "a read of memory", Source: types.SourceTool, Timestamp: time.Now(),
		Metadata: readfact.Label(map[string]string{readfact.KeyTool: "ask_memory"})}
	if res, err := w.alice.BatchInsert(context.Background(), []types.Fact{read}); err != nil || res.Stored != 1 {
		t.Fatalf("seed read: %+v %v", res, err)
	}
	if facts := recalled(alice, `{"query":""}`); has(facts, string(read.ID)) {
		t.Errorf("latest facts include a read: %v", facts)
	}
	if facts := recalled(alice, `{"query":"","metadata":{"kind":"read"}}`); len(facts) != 1 || facts[0]["id"] != string(read.ID) {
		t.Errorf("latest reads = %v; want the one read", facts)
	}
	// No query names no logged read.
	if code, out := apiCall(t, "POST", w.srv+"/v1/recall", alice, `{"query":""}`); code != 200 || out["read_id"] != nil {
		t.Errorf("latest facts carry a read id: %d %v", code, out["read_id"])
	}
	// A count past any store is cut down, not looped on.
	if facts := recalled(alice, `{"query":"","max_facts":4611686018427387904}`); len(facts) < 14 {
		t.Errorf("latest with a huge count = %d facts", len(facts))
	}

	// bob reads team through his grant, and isn't told the fact is also
	// in a project he was never given.
	for _, body := range []string{`{"query":"canary","project":"alice/team"}`, `{"query":"","project":"alice/team"}`} {
		facts := recalled(bob, body)
		if !has(facts, first) {
			t.Errorf("bob's recall %s = %v; want the shared fact", body, facts)
		}
		for _, f := range facts {
			if f["project"] != "team" {
				t.Errorf("bob's recall %s names project %v on %v", body, f["project"], f["id"])
			}
		}
	}
}

// LocalAPI serves the named operations, and only those, for this
// machine's own store, with no account behind the caller.
func TestLocalAPI(t *testing.T) {
	isolateProjectEnv(t)
	dbPath := t.TempDir()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_DB_PATH", dbPath)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := memDB.Insert("the limiter resets at midnight", types.SourceUser, time.Now(), map[string]string{"branch": "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []types.Fact{
		{ID: types.NewFactID(), Content: "a team note", Source: types.SourceUser, Timestamp: time.Now(), Project: "team"},
		{ID: types.NewFactID(), Content: "a teammate's note", Source: types.SourceUser, Timestamp: time.Now(), Project: "carol/plans"},
	} {
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	mux := http.NewServeMux()
	for pattern, h := range LocalAPI(llm.NewMockLLM(), "dashboard", "dashboard",
		"account.get", "facts.get", "memories.recall", "memories.delete", "memories.stats", "projects.list", "shared_projects.list") {
		mux.Handle(pattern, h)
	}
	do := func(method, path, body string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		raw, _ := io.ReadAll(rec.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return rec.Code, out
	}
	names := func(out map[string]any, key string) []string {
		var got []string
		l, _ := out["projects"].([]any)
		for _, p := range l {
			got = append(got, p.(map[string]any)[key].(string))
		}
		return got
	}

	// Signed in to nothing: no account to name, and no error either.
	if code, out := do("GET", "/v1/account", ""); code != 200 || out["account"] != "" || out["server"] != nil {
		t.Errorf("account: %d %v", code, out)
	}
	if code, out := do("GET", "/v1/stats", ""); code != 200 || out["facts"] != float64(3) {
		t.Errorf("stats: %d %v", code, out)
	}
	code, out := do("GET", "/v1/facts/"+string(id), "")
	if meta, _ := out["metadata"].(map[string]any); code != 200 || out["content"] != "the limiter resets at midnight" || meta["branch"] != "main" {
		t.Errorf("fact: %d %v", code, out)
	}
	if code, out := do("GET", "/v1/facts/00000000-0000-4000-8000-000000000000", ""); code != 404 {
		t.Errorf("a fact the store doesn't hold: %d %v", code, out)
	}
	// Its own projects, and apart from them the shared ones it holds.
	if code, out := do("GET", "/v1/projects", ""); code != 200 || strings.Join(names(out, "name"), ",") != "default,team" {
		t.Errorf("projects: %d %v", code, out)
	}
	if code, out := do("GET", "/v1/shared-projects", ""); code != 200 || strings.Join(names(out, "project"), ",") != "carol/plans" {
		t.Errorf("shared projects: %d %v", code, out)
	}
	code, out = do("POST", "/v1/recall", `{"query":"limiter","all_projects":true}`)
	if facts, _ := out["facts"].([]any); code != 200 || len(facts) == 0 || facts[0].(map[string]any)["id"] != string(id) {
		t.Errorf("recall: %d %v", code, out)
	}
	code, out = do("POST", "/v1/memories/delete", `{"all":true,"project":"team"}`)
	if code != 200 || out["deleted"] != float64(1) {
		t.Errorf("delete all of team: %d %v", code, out)
	}
	code, out = do("POST", "/v1/memories/delete", `{"fact_ids":["00000000-0000-4000-8000-000000000000"]}`)
	if code != 200 || out["deleted"] != float64(0) || out["not_found"] != float64(1) {
		t.Errorf("delete a fact already gone: %d %v", code, out)
	}

	// An operation that wasn't named isn't served, whatever the registry holds.
	if code, out := do("GET", "/v1/sources", ""); code != 404 || errCode(out) != "not_found" {
		t.Errorf("an operation LocalAPI wasn't asked for: %d %v", code, out)
	}
	defer func() {
		if recover() == nil {
			t.Error("LocalAPI accepted a name that isn't an operation")
		}
	}()
	LocalAPI(llm.NewMockLLM(), "dashboard", "dashboard", "memories.nonesuch")
}

// The latest facts, asked for from a directory whose project has none of
// its own, broaden to every project as a ranked recall does.
func TestLatestFactsBroaden(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	id := addTestFact(t, RequestScope{}, "the limiter resets at midnight", "dan")
	if _, err := AddMembershipSrv(l, RequestScope{}, string(id), "elsewhere", nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_DEFAULT_PROJECT", "empty-here")
	out, err := RecallMemory(l, RequestScope{}, "", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "broadened to all projects") || !strings.Contains(out, "limiter resets") {
		t.Errorf("latest facts from an empty project:\n%s", out)
	}
}
