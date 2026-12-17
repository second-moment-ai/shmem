package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Old-schema DDL for the two log tables, as stores carried them before
// ts_ms existed.
const (
	oldActivityLogDDL = `CREATE TABLE activity_log (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp    TEXT NOT NULL DEFAULT (datetime('now')),
		event_type   TEXT NOT NULL,
		caller_user  TEXT NOT NULL DEFAULT '',
		caller_agent TEXT NOT NULL DEFAULT '',
		status       TEXT NOT NULL DEFAULT ''
	)`
	oldRetrievalsDDL = `CREATE TABLE retrievals (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp    TEXT NOT NULL DEFAULT (datetime('now')),
		fact_id      TEXT NOT NULL,
		query_string TEXT,
		event_type   TEXT NOT NULL,
		caller_user  TEXT NOT NULL DEFAULT '',
		caller_agent TEXT NOT NULL DEFAULT ''
	)`
)

// logTsBase is the first old row's time; row i is i seconds later.
var logTsBase = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

// oldLogStore writes a database holding only the two log tables in their
// old shape, with nActivity and nRetrievals rows, and extra statements run
// after. It returns the store directory; the next Open upgrades it.
func oldLogStore(t *testing.T, nActivity, nRetrievals int, extra ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "facts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{oldActivityLogDDL, oldRetrievalsDDL}
	for i := 0; i < nActivity; i++ {
		stmts = append(stmts, fmt.Sprintf(
			`INSERT INTO activity_log(timestamp, event_type) VALUES ('%s', 'recall')`,
			logTsBase.Add(time.Duration(i)*time.Second).Format(logTimestampLayout)))
	}
	for i := 0; i < nRetrievals; i++ {
		stmts = append(stmts, fmt.Sprintf(
			`INSERT INTO retrievals(timestamp, fact_id, event_type) VALUES ('%s', 'f%d', 'ask')`,
			logTsBase.Add(time.Duration(i)*time.Second).Format(logTimestampLayout), i))
	}
	for _, q := range append(stmts, extra...) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return dir
}

// logTsPace sets the ts_ms backfill's pacing for one test.
func logTsPace(t *testing.T, batch int64, yield, budget time.Duration) {
	t.Helper()
	b, y, g := logTsBatch, logTsYield, openBudget
	t.Cleanup(func() { logTsBatch, logTsYield, openBudget = b, y, g })
	logTsBatch, logTsYield, openBudget = batch, yield, budget
}

// tsMsByRowid returns table's ts_ms values in rowid order; -1 for NULL.
func tsMsByRowid(t *testing.T, s *FactStore, table string) []int64 {
	t.Helper()
	rows, err := s.db.Query(`SELECT ts_ms FROM ` + table + ` ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v sql.NullInt64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v.Valid {
			out = append(out, v.Int64)
		} else {
			out = append(out, -1)
		}
	}
	return out
}

// wantOldTsMs is what the backfill must give the first n old rows.
func wantOldTsMs(n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = logTsBase.Add(time.Duration(i) * time.Second).UnixMilli()
	}
	return out
}

func equalInts(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mustOpen(t *testing.T, dir string) *FactStore {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A fresh store has ts_ms, its index and its trigger on both tables, and
// nothing to backfill.
func TestLogTs_FreshStore(t *testing.T) {
	s := newTestStore(t)
	for _, tb := range logTsTables {
		ok, err := logTsSchemaComplete(s.db, tb)
		if err != nil || !ok {
			t.Errorf("%s: schema complete = %v, %v; want true", tb.name, ok, err)
		}
	}
	if p, err := logTsPending(s.db); err != nil || len(p) != 0 {
		t.Errorf("pending = %v, %v; want none", p, err)
	}
	if !s.activityTsMs || !s.retrievalsTsMs {
		t.Errorf("writer flags = %v, %v; want true, true", s.activityTsMs, s.retrievalsTsMs)
	}
}

// A store with the old tables gets ts_ms filled from timestamp, in batches,
// and its schema version does not move.
func TestLogTs_BackfillOldSchema(t *testing.T) {
	logTsPace(t, 3, 0, time.Minute)
	dir := oldLogStore(t, 10, 7,
		// A timestamp SQLite cannot parse gets no ts_ms and does not stall
		// the backfill.
		`INSERT INTO activity_log(timestamp, event_type) VALUES ('garbage', 'recall')`)
	s := mustOpen(t, dir)
	defer s.Close()

	if got, want := tsMsByRowid(t, s, "activity_log"), append(wantOldTsMs(10), -1); !equalInts(got, want) {
		t.Errorf("activity_log ts_ms = %v, want %v", got, want)
	}
	if got, want := tsMsByRowid(t, s, "retrievals"), wantOldTsMs(7); !equalInts(got, want) {
		t.Errorf("retrievals ts_ms = %v, want %v", got, want)
	}
	if p, err := logTsPending(s.db); err != nil || len(p) != 0 {
		t.Errorf("pending after backfill = %v, %v; want none", p, err)
	}
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != CurrentSchemaVersion {
		t.Errorf("user_version = %d, want %d", v, CurrentSchemaVersion)
	}
	// Existing readers are unchanged.
	if _, err := s.WAW(52); err != nil {
		t.Errorf("WAW: %v", err)
	}
}

// One open spends at most its budget, and the next resumes from the saved
// point rather than start over.
func TestLogTs_BackfillResumes(t *testing.T) {
	logTsPace(t, 2, 0, 0) // one batch of two rowids per open
	dir := oldLogStore(t, 5, 3)

	s := mustOpen(t, dir)
	// activity_log sorts first, so the first open covers its rowids 1-2.
	if got, want := tsMsByRowid(t, s, "activity_log"), append(wantOldTsMs(2), -1, -1, -1); !equalInts(got, want) {
		t.Errorf("after one open: %v, want %v", got, want)
	}
	// Clear a covered row: a backfill that started over would refill it.
	if _, err := s.db.Exec(`UPDATE activity_log SET ts_ms = NULL WHERE rowid = 1`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	for range 5 {
		mustOpen(t, dir).Close()
	}
	s = mustOpen(t, dir)
	defer s.Close()
	want := wantOldTsMs(5)
	want[0] = -1
	if got := tsMsByRowid(t, s, "activity_log"); !equalInts(got, want) {
		t.Errorf("activity_log after resume = %v, want %v", got, want)
	}
	if got, want := tsMsByRowid(t, s, "retrievals"), wantOldTsMs(3); !equalInts(got, want) {
		t.Errorf("retrievals after resume = %v, want %v", got, want)
	}
	if p, err := logTsPending(s.db); err != nil || len(p) != 0 {
		t.Errorf("pending = %v, %v; want none", p, err)
	}
}

// An older binary inserts without ts_ms; the trigger fills it from
// timestamp, whether the writer set timestamp or took the default.
func TestLogTs_TriggerFillsOlderBinaryInserts(t *testing.T) {
	s := newTestStore(t)
	before := time.Now().Truncate(time.Second).UnixMilli()
	for _, q := range []string{
		`INSERT INTO activity_log(event_type, status, caller_user, caller_agent, timestamp) VALUES ('ask', '', 'u', 'a', '2026-03-01 09:00:05')`,
		`INSERT INTO activity_log(event_type) VALUES ('recall')`,
		`INSERT INTO retrievals(fact_id, event_type, timestamp) VALUES ('f', 'ask', '2026-03-01 09:00:05')`,
		`INSERT INTO retrievals(fact_id, event_type) VALUES ('g', 'recall')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	after := time.Now().UnixMilli()
	explicit := logTsBase.Add(5 * time.Second).UnixMilli()
	for _, tb := range []string{"activity_log", "retrievals"} {
		got := tsMsByRowid(t, s, tb)
		if len(got) != 2 || got[0] != explicit {
			t.Fatalf("%s ts_ms = %v, want [%d, now]", tb, got, explicit)
		}
		if got[1] < before || got[1] > after || got[1]%1000 != 0 {
			t.Errorf("%s default-timestamp ts_ms = %d, want a whole second in [%d, %d]", tb, got[1], before, after)
		}
	}
}

// New writes set ts_ms with millisecond precision, and timestamp as
// before: the same moment, as datetime('now') text.
func TestLogTs_NewWritesSetMs(t *testing.T) {
	s := newTestStore(t)
	before := time.Now().UnixMilli()
	if err := s.LogActivityWithStatus("ask", "succeeded", "u", "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.LogRetrievals("recall", []string{"f1", "f2"}, "q", "u", "a"); err != nil {
		t.Fatal(err)
	}
	after := time.Now().UnixMilli()
	for _, tb := range []string{"activity_log", "retrievals"} {
		rows, err := s.db.Query(`SELECT timestamp, ts_ms FROM ` + tb)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			n++
			var ts string
			var ms int64
			if err := rows.Scan(&ts, &ms); err != nil {
				t.Fatal(err)
			}
			if ms < before || ms > after {
				t.Errorf("%s ts_ms = %d, want in [%d, %d]", tb, ms, before, after)
			}
			if want := time.UnixMilli(ms).UTC().Format(logTimestampLayout); ts != want {
				t.Errorf("%s timestamp = %q, want %q (the second of ts_ms)", tb, ts, want)
			}
		}
		rows.Close()
		if n == 0 {
			t.Errorf("%s: no rows written", tb)
		}
	}
}

// If the migration cannot complete (here a table squats on the index's
// name), the store still opens and logs, without ts_ms on that table;
// the other table is migrated, and a later open finishes the job.
func TestLogTs_MigrationFailureDoesNotFailOpen(t *testing.T) {
	logTsPace(t, 2, 0, time.Minute)
	dir := oldLogStore(t, 3, 3, `CREATE TABLE idx_activity_ts_ms (x)`)
	s := mustOpen(t, dir)
	if hasLogTsColumn(s.db, "activity_log") || s.activityTsMs {
		t.Error("activity_log got ts_ms though its index could not be created")
	}
	if !s.retrievalsTsMs {
		t.Error("retrievals not migrated")
	}
	if err := s.LogActivityWithStatus("ask", "succeeded", "u", "a"); err != nil {
		t.Errorf("logging without ts_ms: %v", err)
	}
	if err := s.LogRetrievals("recall", []string{"f"}, "", "u", "a"); err != nil {
		t.Errorf("LogRetrievals: %v", err)
	}
	if _, err := s.db.Exec(`DROP TABLE idx_activity_ts_ms`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = mustOpen(t, dir)
	defer s.Close()
	got := tsMsByRowid(t, s, "activity_log")
	if len(got) != 4 || !equalInts(got[:3], wantOldTsMs(3)) || got[3] <= 0 {
		t.Errorf("activity_log ts_ms after retry = %v", got)
	}
	if !s.activityTsMs {
		t.Error("writer flag not set after the retry")
	}
}

// A failing schema transaction or backfill batch does not fail the open.
func TestLogTs_ErrorsDoNotFailOpen(t *testing.T) {
	dir := oldLogStore(t, 3, 3)
	logTsSchemaHook = func(table string) error { return errors.New("database is locked") }
	s := mustOpen(t, dir)
	if s.activityTsMs || s.retrievalsTsMs {
		t.Error("columns added although the schema transaction failed")
	}
	s.Close()
	logTsSchemaHook = nil
	logTsBatchHook = func() error { return errors.New("database is locked") }
	t.Cleanup(func() { logTsSchemaHook, logTsBatchHook = nil, nil })
	s = mustOpen(t, dir)
	if got := tsMsByRowid(t, s, "retrievals"); !equalInts(got, []int64{-1, -1, -1}) {
		t.Errorf("retrievals ts_ms with a failing backfill = %v", got)
	}
	s.Close()
	logTsBatchHook = nil
	s = mustOpen(t, dir)
	defer s.Close()
	if got := tsMsByRowid(t, s, "retrievals"); !equalInts(got, wantOldTsMs(3)) {
		t.Errorf("retrievals ts_ms after recovery = %v", got)
	}
}

// Several processes opening an old store at once all succeed, and the
// columns are added once.
func TestLogTs_ConcurrentOpens(t *testing.T) {
	// The fixture leaves the store in rollback-journal mode, as a store
	// from before WAL was turned on (or written by another tool) is; the
	// openers race to switch it to WAL. The wal case starts from WAL.
	for _, wal := range []bool{false, true} {
		name := "rollback"
		if wal {
			name = "wal"
		}
		t.Run(name, func(t *testing.T) {
			logTsPace(t, 2, time.Millisecond, time.Minute)
			dir := oldLogStore(t, 20, 20)
			if wal {
				toWAL(t, dir)
			}
			if err := openConcurrently(dir, 6); err != nil {
				t.Fatal(err)
			}
			s := mustOpen(t, dir)
			defer s.Close()
			for _, tb := range []string{"activity_log", "retrievals"} {
				if got := tsMsByRowid(t, s, tb); !equalInts(got, wantOldTsMs(20)) {
					t.Errorf("%s ts_ms = %v", tb, got)
				}
			}
		})
	}
}

// toWAL switches the database in dir to WAL mode.
func toWAL(t *testing.T, dir string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
}

// openConcurrently opens and closes the store in dir from n goroutines at
// once, and returns their errors joined.
func openConcurrently(dir string, n int) error {
	var wg sync.WaitGroup
	errs := make(chan error, n)
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := Open(dir)
			if err == nil {
				err = s.Close()
			}
			if err != nil {
				errs <- fmt.Errorf("concurrent open: %w", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	return errors.Join(all...)
}

// Several processes opening a brand-new store at once (parallel capture
// hooks on a fresh install) all succeed, and leave one complete store.
func TestOpen_ConcurrentFirstOpens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	if err := openConcurrently(dir, 8); err != nil {
		t.Fatal(err)
	}
	s := mustOpen(t, dir)
	defer s.Close()
	for _, col := range []struct{ table, col string }{
		{"facts", "caller_user"}, {"facts", "owner_user"}, {"facts", "dedup_key"},
		{"activity_log", "status"}, {"activity_log", "ts_ms"},
	} {
		if ok, err := columnExists(s.db, col.table, col.col); err != nil || !ok {
			t.Errorf("%s.%s: %v, %v", col.table, col.col, ok, err)
		}
	}
	if err := s.Add(types.Fact{ID: types.NewFactID(), Content: "after the race", Source: types.SourceUser, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// An old store opened read-only opens for reads, with no migration.
func TestLogTs_ReadOnlyOldStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		if err := st.LogActivityWithStatus("recall", "", "u", "a"); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			// The usage log's indexes use ts_ms; a store this old has
			// neither.
			`DROP INDEX idx_activity_read_ts`, `DROP INDEX idx_activity_session`,
			`DROP INDEX idx_activity_cli_join_hash`, `DROP INDEX idx_activity_uptake_pending`, `DELETE FROM log_meta`,
			`DROP TRIGGER activity_log_ts_ms_ai`, `DROP INDEX idx_activity_ts_ms`,
			`ALTER TABLE activity_log DROP COLUMN ts_ms`,
			`DROP TRIGGER retrievals_ts_ms_ai`, `DROP INDEX idx_retrievals_ts_ms`,
			`ALTER TABLE retrievals DROP COLUMN ts_ms`,
			`DROP TABLE log_ts_backfill`,
		} {
			if _, err := st.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.ReadOnly() {
		t.Fatal("store should be read-only")
	}
	if hasLogTsColumn(s.db, "activity_log") {
		t.Error("read-only store was migrated")
	}
	w, err := s.ActivitySince(7)
	if err != nil || w.Recalls != 1 {
		t.Errorf("ActivitySince = %+v, %v; want one recall", w, err)
	}
}
