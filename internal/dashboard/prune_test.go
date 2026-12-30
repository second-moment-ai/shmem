package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A bulk prune deletes through the sharing layer, so a shared fact in
// the pruned range is retracted from its space (subscribers drop their
// copies) rather than silently deleted only here.
func TestDeleteBefore_RetractsSharedFacts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // keep remotes.Load away from the real ~/.shmem
	t.Setenv("SHMEM_DB_PATH", filepath.Join(root, "db"))

	mock := llm.NewMockLLM()
	memDB, err := db.Open(projects.GetActiveDBPath(), mock, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	var ids []string
	for _, content := range []string{"shared finding", "private scratch note"} {
		id, ierr := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser, Timestamp: old, CallerUser: "dan"})
		if ierr != nil {
			t.Fatal(ierr)
		}
		ids = append(ids, string(id))
	}
	memDB.Save()
	memDB.Close()

	p := sharing.Publisher{Root: root, DBPath: projects.GetActiveDBPath(), ActorUser: "dan", ActorAgent: "test"}
	if _, err := p.Share(ids[:1], "team"); err != nil {
		t.Fatal(err)
	}
	teamPath, err := projects.GetProjectPath("team")
	if err != nil {
		t.Fatal(err)
	}
	if err := permissions.SaveProjectPermissions(teamPath, &permissions.ProjectPermissions{
		Owner: "dan", Grants: []permissions.Grant{{Group: "dan/team", Perms: permissions.PermRead}},
	}); err != nil {
		t.Fatal(err)
	}

	srv := newTestServer(t, mock, mock)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local(srv, httptest.NewRequest(http.MethodPost, "/v1/memories/delete", strings.NewReader(`{"before":"2021-01-01"}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var got struct {
		Deleted       int                 `json:"deleted"`
		Kept          map[string][]string `json:"kept"`
		NotFound      int                 `json:"not_found"`
		RetractedFrom []string            `json:"retracted_from"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Deleted != 2 || len(got.Kept) != 0 || got.NotFound != 0 || !slices.Equal(got.RetractedFrom, []string{"team"}) {
		t.Errorf("prune result = %+v, want 2 deleted, retracted from team", got)
	}

	memDB, err = db.Open(projects.GetActiveDBPath(), mock, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var unshared bool
	for _, f := range all {
		if slices.Contains(ids, string(f.ID)) {
			t.Errorf("%s survived the prune", f.ID)
		}
		if f.Metadata["event"] == "unshare" && f.Metadata["fact_ids"] == ids[0] {
			unshared = true
		}
	}
	if !unshared {
		t.Error("no unshare event for the pruned shared fact — subscribers would keep their copies")
	}
}
