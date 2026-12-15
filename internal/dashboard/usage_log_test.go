package dashboard

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func dashCount(t *testing.T, dbPath, q string) int {
	t.Helper()
	conn, err := sql.Open("sqlite", filepath.Join(dbPath, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// With usage recording on, a dashboard search is still one activity_log
// row, now carrying its usage columns, and what it returned is its
// retrievals rows, ranked. With it off, the rows are the plain ones any
// recall writes, with no usage columns.
func TestRecall_UsageLog(t *testing.T) {
	for _, on := range []bool{true, false} {
		if on {
			t.Setenv("SHMEM_USAGE", "on")
		} else {
			t.Setenv("SHMEM_USAGE", "off")
		}
		srv, dbPath := setupDashboardTest(t)
		req := httptest.NewRequest(http.MethodPost, "/v1/recall", strings.NewReader(`{"query":"seed","all_projects":true}`))
		srv.ServeHTTP(httptest.NewRecorder(), local(srv, req))

		if rows := activityRows(t, dbPath); len(rows) != 1 {
			t.Fatalf("usage %v: %d activity rows, want 1", on, len(rows))
		}
		withCols := dashCount(t, dbPath, `SELECT count(*) FROM activity_log WHERE event_type = 'recall'
			AND read_id IS NOT NULL AND surface = 'dashboard' AND n_retrieved = 1`)
		ranked := dashCount(t, dbPath, `SELECT count(*) FROM retrievals r JOIN activity_log a ON a.read_id = r.read_id
			WHERE r.rank = 1 AND r.cited = 0 AND r.caller_agent = 'dashboard'`)
		all := dashCount(t, dbPath, `SELECT count(*) FROM retrievals`)
		if on && (withCols != 1 || ranked != 1 || all != 1) {
			t.Errorf("usage on: row with columns %d, ranked retrievals %d of %d; want 1, 1, 1", withCols, ranked, all)
		}
		if !on && (withCols != 0 || all != 1) {
			t.Errorf("usage off: row with columns %d, retrievals %d; want 0, 1", withCols, all)
		}
	}
}

// A dashboard ask is one activity_log row with its usage columns.
func TestAsk_UsageLog(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	srv, dbPath := setupDashboardTest(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"question":"what did we work on?"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(httptest.NewRecorder(), local(srv, req))
	if rows := activityRows(t, dbPath); len(rows) != 1 {
		t.Fatalf("%d activity rows, want 1", len(rows))
	}
	if n := dashCount(t, dbPath, `SELECT count(*) FROM activity_log WHERE event_type = 'ask'
		AND read_id IS NOT NULL AND surface = 'dashboard' AND total_ms IS NOT NULL`); n != 1 {
		t.Errorf("ask rows with usage columns = %d, want 1", n)
	}
}
