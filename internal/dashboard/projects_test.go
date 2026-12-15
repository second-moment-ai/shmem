package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Facts in no project are listed as the default project, which selects
// them, not as a nameless project the dropdown would select over "All
// projects"; share events count nowhere.
func TestProjectsListNoProjectAsDefault(t *testing.T) {
	srv, dbPath := setupDashboardTest(t) // seeds one fact in no project
	t.Setenv("SHMEM_ROOT", t.TempDir())  // no project registry
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []types.Fact{
		{ID: types.NewFactID(), Content: "team note", Source: types.SourceUser, Timestamp: time.Now(), Project: "team"},
		{ID: types.NewFactID(), Content: "[share-event] share 1 fact(s) by alice", Source: types.SourceTool, Timestamp: time.Now(),
			Project: "team", Metadata: map[string]string{"kind": "share-event", "event": "share"}},
	} {
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/projects", nil))
	var got struct {
		Projects []struct {
			Name      string `json:"name"`
			FactCount int    `json:"facts"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, p := range got.Projects {
		counts[p.Name] = p.FactCount
		if p.Name == "" {
			t.Errorf("a nameless project is listed: %s", rec.Body.String())
		}
		if p.Name == "team" && p.FactCount != 1 {
			t.Errorf("team = %d facts, want 1 (its share event isn't a fact)", p.FactCount)
		}
	}
	// Facts in no project are the default project, which selects them.
	if counts["default"] != 1 {
		t.Errorf("default = %d, want 1: %s", counts["default"], rec.Body.String())
	}
}

// The Overview counts memories, lists no share events among recent facts,
// and counts the projects the store holds.
func TestOverviewSkipsShareEvents(t *testing.T) {
	srv, dbPath := setupDashboardTest(t) // seeds one fact in no project
	t.Setenv("SHMEM_ROOT", t.TempDir())  // no project registry
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []types.Fact{
		{ID: types.NewFactID(), Content: "team note", Source: types.SourceUser, Timestamp: time.Now(), Project: "team"},
		{ID: types.NewFactID(), Content: "[share-event] share 1 fact(s) by alice", Source: types.SourceTool, Timestamp: time.Now(),
			Project: "team", Metadata: map[string]string{"kind": "share-event", "event": "share"}},
	} {
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	var got struct {
		FactCount int            `json:"facts"`
		Sources   map[string]int `json:"sources"`
		Recent    []struct {
			Content string `json:"content"`
		} `json:"facts_list"`
		Projects []struct{ Name string } `json:"projects"`
	}
	// The overview is these four reads.
	get := func(method, path, body string, into any) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body.String())
		}
		return rec
	}
	get(http.MethodGet, "/v1/stats", "", &got)
	get(http.MethodGet, "/v1/sources", "", &got)
	get(http.MethodGet, "/v1/projects", "", &got)
	var latest struct {
		Facts []struct {
			Content string `json:"content"`
		} `json:"facts"`
	}
	rec := get(http.MethodPost, "/v1/recall", `{"query":"","max_facts":10,"all_projects":true}`, &latest)
	got.Recent = latest.Facts
	if got.FactCount != 2 || len(got.Projects) != 2 || got.Sources["tool"] != 0 || len(got.Recent) != 2 {
		t.Errorf("overview = facts %d, projects %v, sources %v, recent %d; want 2, 2 (team, default), no tool, 2", got.FactCount, got.Projects, got.Sources, len(got.Recent))
	}
	for _, f := range got.Recent {
		if f.Content == "[share-event] share 1 fact(s) by alice" {
			t.Errorf("a share event is among recent facts: %s", rec.Body.String())
		}
	}
}
