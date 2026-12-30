package dashboard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A fact's page gets the facts captured around it in its session.
func TestFactSession(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 2, 14, 10, 0, 0, time.UTC)
	var ids []string
	for i := range 4 {
		id, err := memDB.Insert(fmt.Sprintf("turn %d", i), types.SourceUser, at.Add(time.Duration(i)*time.Minute), map[string]string{"session_id": "s"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(id))
	}
	memDB.Close()
	srv.markDBDirty()

	fetch := func(path string) (int, sharing.SessionView) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var v sharing.SessionView
		_ = json.Unmarshal(rec.Body.Bytes(), &v)
		return rec.Code, v
	}
	code, v := fetch("/api/facts/" + ids[1] + "/session?limit=1")
	if code != 200 || len(v.Before) != 1 || v.Before[0].Content != "turn 0" || v.MoreBefore ||
		len(v.After) != 1 || v.After[0].Content != "turn 2" || !v.MoreAfter {
		t.Errorf("session: %d %+v", code, v)
	}
	for _, c := range []struct {
		path string
		want int
	}{
		{"/api/facts/" + ids[1] + "/session?side=up", 400},
		{"/api/facts/" + ids[1] + "/session?limit=many", 400},
		{"/api/facts/00000000-0000-4000-8000-000000000000/session", 404},
	} {
		if code, _ := fetch(c.path); code != c.want {
			t.Errorf("%s: %d, want %d", c.path, code, c.want)
		}
	}
}
