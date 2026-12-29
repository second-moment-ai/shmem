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

// citingLLM answers citing record [1].
type citingLLM struct{ *llm.MockLLM }

func (citingLLM) CanGenerate() bool { return true }
func (citingLLM) Generate(string) (string, error) {
	return "The seed fact matched ⟦1⟧.", nil
}

func TestAskReturnsCitations(t *testing.T) {
	setupDashboardTest(t)
	srv := newTestServer(t, llm.NewMockLLM(), citingLLM{llm.NewMockLLM()})

	req := httptest.NewRequest(http.MethodPost, "/api/ask", strings.NewReader(`{"question":"what about the seed fact keyword?"}`))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/ask: %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Answer    string `json:"answer"`
		Marked    string `json:"answer_marked"`
		Citations []struct {
			N       int    `json:"n"`
			FactID  string `json:"fact_id"`
			Title   string `json:"title"`
			Created string `json:"created"`
			URL     string `json:"url"`
		} `json:"citations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Answer != "The seed fact matched [1]." || got.Marked != "The seed fact matched ⟦1⟧." || len(got.Citations) != 1 {
		t.Fatalf("response = %s", rec.Body.String())
	}
	c := got.Citations[0]
	if c.N != 1 || c.FactID == "" || c.Title != "seed fact for query keyword match" || c.Created == "" ||
		c.URL != "http://example.com/#/fact/"+c.FactID {
		t.Errorf("citation = %+v", c)
	}
}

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
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/facts/"+string(id), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	var f factDetailJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	if f.ID != string(id) || f.Content != "Runner-7 retry storm: capped retries at 3" || f.Source != "user" ||
		f.Timestamp != "2026-09-02T14:10:00Z" || f.Metadata["stamp_repo"] != "github.com/acme/billing" || f.Metadata["kind"] != "decision" {
		t.Errorf("fact = %+v", f)
	}

	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/facts/00000000-0000-4000-8000-000000000000", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing fact: %d %s, want 404", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/facts/"+string(id), nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("PUT: %d, want 405", rec.Code)
	}
}
