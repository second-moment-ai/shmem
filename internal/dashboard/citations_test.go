package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The fact a cited source opens comes whole, metadata included.
func TestGetFactByID(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 9, 2, 14, 10, 0, 0, time.UTC)
	id, err := memDB.Insert("Runner-7 retry storm: capped retries at 3", types.SourceUser, created,
		map[string]string{"stamp_repo": "github.com/acme/billing", "kind": "decision"})
	memDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	srv.markDBDirty()

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/facts/"+string(id), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	var f struct {
		ID, Content, Source, Created string
		Metadata                     map[string]string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.ID != string(id) || f.Content != "Runner-7 retry storm: capped retries at 3" || f.Source != "user" ||
		f.Created != "2026-09-02T14:10:00Z" || f.Metadata["stamp_repo"] != "github.com/acme/billing" || f.Metadata["kind"] != "decision" {
		t.Errorf("fact = %+v", f)
	}

	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/facts/00000000-0000-4000-8000-000000000000", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing fact: %d %s, want 404", rec.Code, rec.Body.String())
	}
}
