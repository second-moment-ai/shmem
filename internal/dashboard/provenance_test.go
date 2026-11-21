package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// withRemote configures a default remote, which the shared= form needs.
func withRemote(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func getSources(t *testing.T, srv *Server, query string) (int, shareSources) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/shares/sources?"+query, nil))
	var out shareSources
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestShareSources(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)
	t.Setenv("SHMEM_CALLER_USER", "alice@example.com")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 2, 14, 10, 0, 0, time.UTC)
	local, _ := memDB.Insert("runner storm: capped retries at 3", types.SourceUser, at, map[string]string{types.StampRepo: "github.com/acme/billing"})
	placed, _ := memDB.Insert("a note shared as written", types.SourceUser, at, nil)
	memDB.Close()
	srv.markDBDirty()

	const notHere, deleted = "11111111-0000-4000-8000-000000000001", "22222222-0000-4000-8000-000000000002"

	// A distilled fact's sources, given directly, with no server to ask:
	// one here, one not (yet).
	code, got := getSources(t, srv, "sources="+string(local)+","+notHere)
	if code != 200 || len(got.Sources) != 2 {
		t.Fatalf("sources: %d %+v", code, got)
	}
	if s := got.Sources[0]; s.N != 1 || s.Title != "runner storm: capped retries at 3" || s.Repo != "github.com/acme/billing" || s.URL != "http://example.com/#/fact/"+string(local) {
		t.Errorf("local source = %+v", s)
	}
	if s := got.Sources[1]; s.Missing != sourceAbsent || s.URL != "" || s.FactID != notHere {
		t.Errorf("source not on this machine = %+v", s)
	}

	// A share's placed facts: the server says how each was made.
	withRemote(t)
	origCall := callShareTool
	t.Cleanup(func() { callShareTool = origCall })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch args["fact_id"] {
		case "distilled-1":
			return `{"kind":"fact","derived":{"kind":"distilled","source_ids":["` + string(local) + `","` + notHere + `","` + deleted + `"],"deleted":["` + deleted + `"]}}`, nil
		case "copy-1":
			return `{"kind":"fact","derived":{"kind":"redacted"}}`, nil
		case "theirs":
			return `{"kind":"fact","shared_by":"Priya"}`, nil
		case "offline-1":
			return "", errors.New("connection refused")
		}
		return `{"kind":"fact"}`, nil
	}
	// The server names the sources deleted since; one merely not here
	// yet stays neutral.
	_, got = getSources(t, srv, "shared=distilled-1&by=alice@example.com")
	if got.Derived != "distilled" || len(got.Sources) != 3 || got.Sources[0].FactID != string(local) ||
		got.Sources[1].Missing != sourceAbsent || got.Sources[2].Missing != sourceDeleted {
		t.Errorf("distilled share = %+v", got)
	}
	_, got = getSources(t, srv, "shared="+string(placed))
	if got.Derived != "" || len(got.Sources) != 1 || got.Sources[0].FactID != string(placed) {
		t.Errorf("raw share = %+v", got)
	}
	_, got = getSources(t, srv, "shared=copy-1")
	if got.Derived != "redacted" || len(got.Sources) != 1 || got.Sources[0].Missing != sourceUnrecorded {
		t.Errorf("unrecorded redacted copy = %+v", got)
	}
	// A teammate's share: who shared it, and no sources.
	_, got = getSources(t, srv, "shared=x&by=priya@example.com")
	if got.SharedBy != "priya@example.com" || len(got.Sources) != 0 {
		t.Errorf("teammate's share by log = %+v", got)
	}
	// A replica held here is someone else's share even unasked.
	memDB, _ = db.Open(dbPath, llm.NewMockLLM(), nil)
	replica := types.NewFact("priya's shared note", types.SourceUser)
	replica.OwnerUser, replica.CallerUser = "priya@example.com", "priya@example.com"
	replica.Metadata = map[string]string{"via": "sweep"}
	if err := memDB.Store.Add(replica); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	srv.markDBDirty()
	_, got = getSources(t, srv, "shared="+string(replica.ID))
	if got.SharedBy != "priya@example.com" || len(got.Sources) != 0 {
		t.Errorf("replica share = %+v", got)
	}
	// A teammate's fact pulled into this root (written into one of its
	// projects) is theirs too, here and on its own page.
	memDB, _ = db.Open(dbPath, llm.NewMockLLM(), nil)
	pulled := types.NewFact("priya's note written into my project", types.SourceUser)
	pulled.OwnerUser, pulled.CallerUser = "priya@example.com", "priya@example.com"
	pulled.Metadata = map[string]string{"via": "pull", "distilled_from": "priya-private-1"}
	if err := memDB.Store.Add(pulled); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	srv.markDBDirty()
	_, got = getSources(t, srv, "shared="+string(pulled.ID))
	if got.SharedBy != "priya@example.com" || len(got.Sources) != 0 {
		t.Errorf("pulled teammate share = %+v", got)
	}
	_, got = getSources(t, srv, "sources=priya-private-1&of="+string(pulled.ID))
	if got.SharedBy != "priya@example.com" || len(got.Sources) != 0 {
		t.Errorf("pulled teammate fact page = %+v", got)
	}
	// The server can't be asked: how the share was made is unknown, not
	// "shared as written".
	_, got = getSources(t, srv, "shared=offline-1&by=alice@example.com")
	if got.Derived != "" || len(got.Sources) != 1 || got.Sources[0].Missing != sourceUnasked {
		t.Errorf("unasked share = %+v", got)
	}
	_, got = getSources(t, srv, "shared=theirs")
	if got.SharedBy != "Priya" || len(got.Sources) != 0 {
		t.Errorf("teammate's share by server = %+v", got)
	}
}

// With no server, the shared= form is refused; sources= still works.
func TestShareSourcesSharedNeedsServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if code, _ := getSources(t, srv, "shared=x"); code != http.StatusForbidden {
		t.Errorf("shared= with no server: %d, want 403", code)
	}
	if code, _ := getSources(t, srv, ""); code != http.StatusBadRequest {
		t.Errorf("no query: %d, want 400", code)
	}
}
