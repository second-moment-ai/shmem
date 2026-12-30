package dashboard

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The dashboard had a long-standing observability gap: every Ask and
// Search request served real shmem reads but left no trace in the
// activity_log, so downstream analysis ("how often does anyone reach
// for shmem?") undercounted by however much dashboard traffic the
// user had. These tests pin the new instrumentation so the gap
// doesn't silently regress.
//
// We don't try to test the handlers' read paths end-to-end — there's
// no existing test scaffolding for the dashboard, and getting the
// MemoryDB open with realistic facts is more setup than this PR
// needs. Instead we check the activity_log directly: did a row land,
// did it carry the right event_type and caller_agent, and did the
// status get upgraded out of "attempted" before the defer ran.

// setupDashboardTest wires a Server against a real-but-empty shmem
// DB in a temp dir so the handler under test can open MemoryDB, run
// its real recall/QA path against zero facts, and exit through the
// "no facts" or "llm_unavailable" branch. Either way the defer fires
// and we get a row to inspect.
func setupDashboardTest(t *testing.T) (*Server, string) {
	t.Helper()
	dbPath := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dbPath)

	// Touch the DB by opening + closing once so the activity_log table
	// exists before the handler tries to write to it. Real users hit
	// this naturally on first save; in tests we need it pre-created.
	mock := llm.NewMockLLM()
	memDB, err := db.Open(dbPath, mock, nil)
	if err != nil {
		t.Fatalf("seed DB open: %v", err)
	}
	if _, err := memDB.Insert("seed fact for query keyword match", types.SourceUser, time.Now(), nil); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	memDB.Close()

	srv := newTestServer(t, mock, mock)
	return srv, dbPath
}

// activityRows pulls every row from activity_log for the test DB.
// We open SQLite directly rather than going through the store package
// to keep the assertion language explicit ("we expect exactly these
// rows to exist") and avoid any caching surprises.
type activityRow struct {
	EventType   string
	Status      string
	CallerUser  string
	CallerAgent string
}

// activityRows returns ask/recall rows from activity_log, excluding
// the bookkeeping `insert` events the store auto-emits for every
// Insert call (those land for the seed fact too and would mask the
// row count assertions we actually care about).
func activityRows(t *testing.T, dbPath string) []activityRow {
	t.Helper()
	conn, err := sql.Open("sqlite", filepath.Join(dbPath, "facts", "shmem.db"))
	if err != nil {
		t.Fatalf("open activity DB: %v", err)
	}
	defer conn.Close()
	rows, err := conn.Query(`
		SELECT event_type, COALESCE(status, ''), COALESCE(caller_user, ''), COALESCE(caller_agent, '')
		FROM activity_log
		WHERE event_type IN ('ask', 'recall')
		ORDER BY rowid`)
	if err != nil {
		t.Fatalf("query activity_log: %v", err)
	}
	defer rows.Close()
	var out []activityRow
	for rows.Next() {
		var r activityRow
		if err := rows.Scan(&r.EventType, &r.Status, &r.CallerUser, &r.CallerAgent); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, r)
	}
	return out
}

func TestAsk_LogsActivity(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)

	req := httptest.NewRequest(http.MethodPost, "/v1/ask", bytes.NewBufferString(`{"question":"what did we work on?"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local(srv, req))

	rows := activityRows(t, dbPath)
	if len(rows) != 1 {
		t.Fatalf("expected 1 activity row, got %d: %+v", len(rows), rows)
	}
	r := rows[0]
	if r.EventType != "ask" {
		t.Errorf("event_type = %q, want ask", r.EventType)
	}
	if r.CallerAgent != "dashboard" {
		t.Errorf("caller_agent = %q, want dashboard", r.CallerAgent)
	}
	if r.Status == "" || r.Status == "attempted" {
		t.Errorf("status = %q, expected to be upgraded out of attempted by defer", r.Status)
	}
}

func TestRecall_WithQuery_LogsRecall(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)

	req := httptest.NewRequest(http.MethodPost, "/v1/recall", bytes.NewBufferString(`{"query":"seed","all_projects":true}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local(srv, req))

	rows := activityRows(t, dbPath)
	if len(rows) != 1 {
		t.Fatalf("expected 1 activity row, got %d: %+v", len(rows), rows)
	}
	r := rows[0]
	if r.EventType != "recall" {
		t.Errorf("event_type = %q, want recall", r.EventType)
	}
	if r.CallerAgent != "dashboard" {
		t.Errorf("caller_agent = %q, want dashboard", r.CallerAgent)
	}
	if r.Status != "succeeded" && r.Status != "no_facts" {
		t.Errorf("status = %q, want succeeded or no_facts (defer should have upgraded it past attempted)", r.Status)
	}
}

// A recall with no query serves the recent-facts feed, which is passive
// browsing rather than a reach for memory. It must not write to
// activity_log — otherwise every dashboard page load would inflate the
// recall count.
func TestRecall_WithoutQuery_DoesNotLog(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)

	req := httptest.NewRequest(http.MethodPost, "/v1/recall", bytes.NewBufferString(`{"query":"","max_facts":10,"all_projects":true}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local(srv, req))
	var got struct {
		Facts []struct{ Content string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Facts) != 1 || got.Facts[0].Content != "seed fact for query keyword match" {
		t.Fatalf("latest facts = %s (%v)", rec.Body.String(), err)
	}

	rows := activityRows(t, dbPath)
	if len(rows) != 0 {
		t.Errorf("expected 0 activity rows for empty-query browse, got %d: %+v", len(rows), rows)
	}
}

// The overview's counts are pure dashboard navigation. Same invariant.
func TestStats_DoesNotLog(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/stats", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local(srv, req))

	rows := activityRows(t, dbPath)
	if len(rows) != 0 {
		t.Errorf("expected 0 activity rows for overview load, got %d: %+v", len(rows), rows)
	}
}
