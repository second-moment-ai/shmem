package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// usageLogObjects are the tables and indexes the usage log schema adds.
var usageLogObjects = []string{
	"hook_runs", "sessions", "log_meta",
	"idx_activity_read_id", "idx_activity_read_ts", "idx_activity_session", "idx_activity_tool_use",
	"idx_activity_cli_join_hash", "idx_retrievals_read_id", "idx_hook_runs_ts", "idx_hook_runs_session",
	"idx_sessions_cwd", "idx_sessions_last_seen",
}

func hasColumn(t *testing.T, db *sql.DB, table, col string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func assertUsageLogSchema(t *testing.T, s *FactStore) {
	t.Helper()
	if !s.usageLog || !usage.SchemaReady(s.db) {
		t.Fatalf("usage log not ready: flag %v", s.usageLog)
	}
	for _, c := range []string{"read_id", "surface", "session_id", "session_source", "tool_use_id", "cwd_hash",
		"branch", "project", "cross_user", "abstain_reason", "model", "retrieval_ms", "synthesis_ms",
		"total_ms", "n_retrieved", "n_cited", "query_hash", "cli_join_hash"} {
		if !hasColumn(t, s.db, "activity_log", c) {
			t.Errorf("activity_log lacks %s", c)
		}
	}
	for _, c := range []string{"read_id", "rank", "cited", "origin"} {
		if !hasColumn(t, s.db, "retrievals", c) {
			t.Errorf("retrievals lacks %s", c)
		}
	}
	for _, name := range usageLogObjects {
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = ?`, name).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s missing (%v)", name, err)
		}
	}
}

func TestUsageLog_FreshStore(t *testing.T) {
	s := newTestStore(t)
	assertUsageLogSchema(t, s)
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != CurrentSchemaVersion {
		t.Errorf("user_version = %d, %v; the usage log must not bump it", v, err)
	}
}

// A store whose log tables have their old shape gets the new columns, and
// an older binary's raw inserts still work: ts_ms comes from the trigger
// and the read columns stay empty.
func TestUsageLog_OldShapeStore(t *testing.T) {
	dir := oldLogStore(t, 3, 2)
	s := mustOpen(t, dir)
	defer s.Close()
	assertUsageLogSchema(t, s)
	for _, q := range []string{
		`INSERT INTO activity_log(event_type, status, caller_user, caller_agent) VALUES ('ask', 'succeeded', 'u', 'a')`,
		`INSERT INTO retrievals(fact_id, query_string, event_type, caller_user, caller_agent) VALUES ('f', 'q', 'ask', 'u', 'a')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("older-binary insert: %v", err)
		}
	}
	var ts sql.NullInt64
	var readID, qh sql.NullString
	var surface, session string
	var total sql.NullInt64
	if err := s.db.QueryRow(`SELECT ts_ms, read_id, surface, session_id, total_ms, cli_join_hash FROM activity_log
		ORDER BY rowid DESC LIMIT 1`).Scan(&ts, &readID, &surface, &session, &total, &qh); err != nil {
		t.Fatal(err)
	}
	if !ts.Valid || readID.Valid || surface != "" || session != "" || total.Valid || qh.Valid {
		t.Errorf("older-binary activity row: ts_ms %v read_id %v surface %q session %q total %v cli_join_hash %v",
			ts, readID, surface, session, total, qh)
	}
	var rts sql.NullInt64
	var rid sql.NullString
	var rank, cited sql.NullInt64
	if err := s.db.QueryRow(`SELECT ts_ms, read_id, rank, cited FROM retrievals ORDER BY rowid DESC LIMIT 1`).
		Scan(&rts, &rid, &rank, &cited); err != nil {
		t.Fatal(err)
	}
	if !rts.Valid || rid.Valid || rank.Valid || cited.Valid {
		t.Errorf("older-binary retrieval row: ts_ms %v read_id %v rank %v cited %v", rts, rid, rank, cited)
	}
	// The old rows are kept, with ts_ms backfilled.
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM activity_log WHERE read_id IS NULL AND ts_ms IS NOT NULL`).Scan(&n); err != nil || n != 4 {
		t.Errorf("activity rows with ts_ms and no read = %d, %v; want 4", n, err)
	}
}

// A store at usage schema 1 (v0.3.49 to v0.3.51) moves to 2 on open: its
// query_hash values are copied into cli_join_hash, the old index goes, and
// query_hash stays, so a version-1 binary can keep inserting it by name.
func TestUsageLog_Version1To2(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s := mustOpen(t, dir)
	for _, q := range []string{
		`INSERT INTO activity_log(event_type, status, caller_user, caller_agent, read_id, surface, query_hash)
			VALUES ('ask', 'succeeded', 'u', 'a', 'r1', 'cli', 'abc')`,
		`DROP INDEX idx_activity_cli_join_hash`,
		`CREATE INDEX idx_activity_query_hash ON activity_log(query_hash, ts_ms) WHERE query_hash IS NOT NULL`,
		`UPDATE log_meta SET value = '1' WHERE key = 'usage_schema'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s = mustOpen(t, dir)
	defer s.Close()
	assertUsageLogSchema(t, s)
	var h sql.NullString
	if err := s.db.QueryRow(`SELECT cli_join_hash FROM activity_log WHERE read_id = 'r1'`).Scan(&h); err != nil || h.String != "abc" {
		t.Errorf("cli_join_hash = %v, %v; want abc copied from query_hash", h, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'idx_activity_query_hash'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("idx_activity_query_hash still present: %d, %v", n, err)
	}
	// A version-1 binary's insert, naming query_hash, still works.
	if _, err := s.db.Exec(`INSERT INTO activity_log(event_type, status, caller_user, caller_agent, read_id, surface, query_hash)
		VALUES ('ask', 'succeeded', 'u', 'a', 'r2', 'cli', 'def')`); err != nil {
		t.Errorf("version-1 insert: %v", err)
	}
}

// A migration that fails (here, a view named like one of its tables)
// does not stop the store opening; usage writes are skipped, and a later
// open, once the conflict is gone, completes it.
func TestUsageLog_MigrationFailureOpensAndRetries(t *testing.T) {
	dir := oldLogStore(t, 1, 1, `CREATE VIEW hook_runs AS SELECT 1 AS x`)
	s := mustOpen(t, dir)
	if s.usageLog || usage.SchemaReady(s.db) {
		t.Fatal("usage log reported ready despite the conflicting view")
	}
	// All or nothing: the columns were not left half added.
	if hasColumn(t, s.db, "activity_log", "read_id") {
		t.Error("activity_log.read_id committed without the rest of the schema")
	}
	// The store works, and logs the old way.
	if err := s.LogActivityWithStatus("recall", "succeeded", "u", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP VIEW hook_runs`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = mustOpen(t, dir)
	defer s.Close()
	assertUsageLogSchema(t, s)
}

// A failure from inside the transaction is retried the same way.
func TestUsageLog_HookFailureRetries(t *testing.T) {
	usageLogSchemaHook = func() error { return sql.ErrConnDone }
	dir := filepath.Join(t.TempDir(), "facts")
	s := mustOpen(t, dir)
	if s.usageLog {
		t.Fatal("ready despite failed migration")
	}
	s.Close()
	usageLogSchemaHook = nil
	s = mustOpen(t, dir)
	defer s.Close()
	assertUsageLogSchema(t, s)
}

// A read-only store from before the usage log opens and reads, and is not
// migrated.
func TestUsageLog_ReadOnlyOldStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		if err := st.LogActivityWithStatus("recall", "", "u", "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`DROP TABLE log_meta`); err != nil {
			t.Fatal(err)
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
	if s.usageLog || usage.SchemaReady(s.db) {
		t.Error("read-only store reports the usage log ready")
	}
	if w, err := s.ActivitySince(7); err != nil || w.Recalls != 1 {
		t.Errorf("ActivitySince = %+v, %v; want one recall", w, err)
	}
}

func storeCount(t *testing.T, s *FactStore, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func hookRunLog(factID string) LogFn {
	return func(x usage.DBTX) error {
		return usage.InsertHookRun(x, usage.HookRun{SessionID: "S", Event: "Stop", Outcome: usage.HookSaved, FactID: factID})
	}
}

// A saved hook's row commits with its fact, or neither does; a failure of
// the row alone never loses the fact.
func TestAddWithLog_OneTransaction(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	s := newTestStore(t)
	add := func(id string, logFn LogFn) (bool, error) {
		return s.AddWithLog(types.Fact{ID: types.FactID(id), Content: "c " + id, Source: types.SourceUser,
			Timestamp: time.Now(), Project: "p"}, logFn)
	}

	if logged, err := add("f1", hookRunLog("f1")); err != nil || !logged {
		t.Fatalf("AddWithLog = %v, %v", logged, err)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM hook_runs WHERE fact_id = 'f1'`); n != 1 {
		t.Errorf("hook_runs for f1 = %d, want 1", n)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM sessions WHERE session_id = 'S'`); n != 1 {
		t.Errorf("session not upserted with the fact")
	}

	// The transaction fails after both are written: neither commits.
	addWithLogBeforeCommit = func() error { return errors.New("forced") }
	_, err := add("f2", hookRunLog("f2"))
	addWithLogBeforeCommit = nil
	if err == nil {
		t.Fatal("forced failure not returned")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM facts WHERE id = 'f2'`); n != 0 {
		t.Error("fact committed although its transaction failed")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM hook_runs WHERE fact_id = 'f2'`); n != 0 {
		t.Error("hook run committed although its transaction failed")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM memberships WHERE fact_id = 'f2'`); n != 0 {
		t.Error("membership committed although its transaction failed")
	}

	// The row fails on its own: the fact commits without it.
	logged, err := add("f3", func(x usage.DBTX) error {
		if err := hookRunLog("f3")(x); err != nil {
			return err
		}
		return errors.New("row failed after writing")
	})
	if err != nil || logged {
		t.Fatalf("AddWithLog with a failing row = %v, %v; want the fact saved, unlogged", logged, err)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM facts WHERE id = 'f3'`); n != 1 {
		t.Error("fact lost to a failed usage row")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM hook_runs WHERE fact_id = 'f3'`); n != 0 {
		t.Error("a failed usage row's partial write committed")
	}

	// The row's failure rolls back the whole transaction, as SQLite
	// does on SQLITE_FULL, IOERR or NOMEM (forced here with a ROLLBACK):
	// the fact is inserted again on its own.
	logged, err = add("f5", func(x usage.DBTX) error {
		if err := hookRunLog("f5")(x); err != nil {
			return err
		}
		if _, err := x.Exec(`ROLLBACK`); err != nil {
			return err
		}
		return errors.New("database or disk is full")
	})
	if err != nil || logged {
		t.Fatalf("AddWithLog after a full rollback = %v, %v; want the fact saved, unlogged", logged, err)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM facts WHERE id = 'f5'`); n != 1 {
		t.Error("fact lost to a log failure that rolled back its transaction")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM memberships WHERE fact_id = 'f5' AND project = 'p'`); n != 1 {
		t.Error("membership lost with the rolled-back transaction")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM hook_runs WHERE fact_id = 'f5'`); n != 0 {
		t.Error("the rolled-back row committed")
	}

	// Usage off: the plain Add, no row.
	t.Setenv("SHMEM_USAGE", "off")
	if logged, err := add("f4", hookRunLog("f4")); err != nil || logged {
		t.Errorf("AddWithLog with usage off = %v, %v", logged, err)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM hook_runs WHERE fact_id = 'f4'`); n != 0 {
		t.Error("hook run written with usage off")
	}
}

// A read is one activity_log row and its retrievals rows, linked by
// read_id; with usage off, or no usage log, they are the plain rows.
func TestLogRead_OneRowAndRetrievals(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	s := newTestStore(t)
	r := &usage.Read{ID: "r_1", Time: time.Now().Add(-50 * time.Millisecond), Surface: usage.SurfaceMCP,
		SessionID: "S", Cites: []usage.Cite{{N: 1, FactID: "b", Origin: usage.OriginOtherAgent}}, NCited: 1}
	if err := s.LogReadRetrievals("ask", []string{"a", "b"}, "q", "u", "agent", r); err != nil {
		t.Fatal(err)
	}
	if err := s.LogRead("ask", "succeeded", "u", "agent", r); err != nil {
		t.Fatal(err)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM activity_log WHERE event_type = 'ask'`); n != 1 {
		t.Errorf("ask rows = %d, want 1", n)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM activity_log WHERE read_id = 'r_1' AND status = 'succeeded'
		AND caller_user = 'u' AND surface = 'mcp' AND session_id = 'S' AND session_source = 'client'
		AND total_ms >= 50 AND ts_ms IS NOT NULL`); n != 1 {
		t.Error("the read's row lacks its columns")
	}
	if n := storeCount(t, s, `SELECT count(*) FROM retrievals WHERE read_id = 'r_1' AND query_string = 'q' AND ts_ms IS NOT NULL
		AND ((fact_id = 'a' AND rank = 1 AND cited = 0 AND origin IS NULL) OR
		     (fact_id = 'b' AND rank = 2 AND cited = 1 AND origin = 'other_agent'))`); n != 2 {
		t.Errorf("retrievals rows = %d, want 2 ranked, b cited", n)
	}

	// Usage off: the same calls write the plain rows.
	t.Setenv("SHMEM_USAGE", "off")
	r2 := &usage.Read{ID: "r_2"}
	_ = s.LogReadRetrievals("recall", []string{"c"}, "", "u", "agent", r2)
	_ = s.LogRead("recall", "no_facts", "u", "agent", r2)
	if n := storeCount(t, s, `SELECT count(*) FROM activity_log WHERE event_type = 'recall' AND read_id IS NULL`); n != 1 {
		t.Errorf("plain recall rows = %d, want 1", n)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM retrievals WHERE fact_id = 'c' AND read_id IS NULL AND rank IS NULL`); n != 1 {
		t.Errorf("plain retrievals rows = %d, want 1", n)
	}
}

// A store whose usage log migration failed still logs every read, the
// plain way, and skips usage rows.
func TestLogRead_SkipsWithoutUsageLog(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := oldLogStore(t, 0, 0, `CREATE VIEW hook_runs AS SELECT 1 AS x`)
	s := mustOpen(t, dir)
	defer s.Close()
	r := &usage.Read{ID: "r_1", Cites: []usage.Cite{{N: 1, FactID: "a"}}}
	if err := s.LogReadRetrievals("ask", []string{"a"}, "q", "u", "agent", r); err != nil {
		t.Fatal(err)
	}
	if err := s.LogRead("ask", "succeeded", "u", "agent", r); err != nil {
		t.Fatal(err)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM activity_log WHERE event_type = 'ask'`); n != 1 {
		t.Errorf("ask rows = %d, want 1", n)
	}
	if n := storeCount(t, s, `SELECT count(*) FROM retrievals`); n != 1 {
		t.Errorf("retrievals rows = %d, want 1", n)
	}
	logged, err := s.AddWithLog(types.Fact{ID: "f", Content: "c", Source: types.SourceUser, Timestamp: time.Now()}, hookRunLog("f"))
	if err != nil || logged {
		t.Errorf("AddWithLog without a usage log = %v, %v; want saved, unlogged", logged, err)
	}
}

// Telemetry and the dashboard count activity_log rows by event type and
// time; the usage columns change none of their answers.
func TestActivityCountsUnchangedByUsageColumns(t *testing.T) {
	type counts struct {
		w     ActivityWindow
		waw   []WeeklyActivity
		weeks int
	}
	run := func(usageOn bool) counts {
		t.Helper()
		if usageOn {
			t.Setenv("SHMEM_USAGE", "on")
		} else {
			t.Setenv("SHMEM_USAGE", "off")
		}
		s := newTestStore(t)
		for i, ev := range []string{"ask", "recall", "recall", "ask"} {
			r := &usage.Read{ID: usage.NewReadID(), Surface: usage.SurfaceCLI}
			if err := s.LogRead(ev, "succeeded", fmt.Sprintf("u%d", i%2), "a", r); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 3; i++ {
			if err := s.LogActivity("insert", "u0", "a"); err != nil {
				t.Fatal(err)
			}
		}
		var c counts
		var err error
		if c.w, err = s.ActivitySince(7); err != nil {
			t.Fatal(err)
		}
		if c.waw, err = s.WAW(4); err != nil {
			t.Fatal(err)
		}
		if c.weeks, err = s.ActiveWeeks(4); err != nil {
			t.Fatal(err)
		}
		return c
	}
	on, off := run(true), run(false)
	if !reflect.DeepEqual(on, off) {
		t.Errorf("with usage columns %+v, without %+v", on, off)
	}
	if on.w.AskMemory != 2 || on.w.Recalls != 2 || on.w.Inserts != 3 || on.w.UniqueUsers != 2 || on.weeks != 1 {
		t.Errorf("counts = %+v", on)
	}
}

// Reads logged at once from several processes all keep their usage
// columns. A read with no session id looks one up in sessions before it
// inserts; in a deferred transaction, another process's commit between
// the two failed the insert with SQLITE_BUSY_SNAPSHOT, and the read fell
// back to a plain row.
func TestLogRead_ConcurrentKeepsUsageColumns(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := filepath.Join(t.TempDir(), "facts")
	const procs, reads = 6, 30
	stores := make([]*FactStore, procs)
	for i := range stores {
		stores[i] = mustOpen(t, dir)
		defer stores[i].Close()
	}
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range reads {
				r := &usage.Read{ID: fmt.Sprintf("r_%d_%d", i, j), Time: time.Now(), Surface: usage.SurfaceMCP,
					CwdHash: usage.HashCwd("/home/user/proj"), Agent: "claude-code"}
				if err := s.LogRead("recall", "succeeded", "u", "a", r); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if n := storeCount(t, stores[0], `SELECT count(*) FROM activity_log WHERE read_id IS NOT NULL`); n != procs*reads {
		t.Errorf("rows with usage columns = %d, want %d (the rest fell back to plain rows)", n, procs*reads)
	}
}

// Facts saved with their usage rows at once from several processes (each
// a fresh connection, as each capture hook is) all commit, waiting out
// busy_timeout. In a deferred transaction, the fact's INSERT on a
// connection's first use of facts_fts read before it wrote, and its
// upgrade to the write lock failed at once with "database is locked":
// the capture was lost.
func TestAddWithLog_ConcurrentSaves(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := filepath.Join(t.TempDir(), "facts")
	const procs, adds = 8, 10
	stores := make([]*FactStore, procs)
	for i := range stores {
		stores[i] = mustOpen(t, dir)
		defer stores[i].Close()
	}
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range adds {
				id := fmt.Sprintf("f_%d_%d", i, j)
				logged, err := s.AddWithLog(types.Fact{ID: types.FactID(id), Content: "c " + id, Source: types.SourceUser,
					Timestamp: time.Now(), Project: "p"}, func(x usage.DBTX) error {
					_, err := usage.InsertHookRunID(x, usage.HookRun{SessionID: fmt.Sprintf("S%d", i),
						Event: "Stop", Outcome: usage.HookSaved, FactID: id})
					return err
				})
				if err != nil || !logged {
					t.Errorf("AddWithLog(%s) = %v, %v; want saved and logged", id, logged, err)
				}
			}
		}()
	}
	wg.Wait()
	if n := storeCount(t, stores[0], `SELECT count(*) FROM facts`); n != procs*adds {
		t.Errorf("facts = %d, want %d", n, procs*adds)
	}
	if n := storeCount(t, stores[0], `SELECT count(*) FROM hook_runs`); n != procs*adds {
		t.Errorf("hook_runs = %d, want %d", n, procs*adds)
	}
}

// A read's retrievals rows, logged at once from several processes, all
// keep their read id rather than falling back to plain rows.
func TestLogReadRetrievals_ConcurrentKeepsReadID(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := filepath.Join(t.TempDir(), "facts")
	const procs, reads = 8, 10
	stores := make([]*FactStore, procs)
	for i := range stores {
		stores[i] = mustOpen(t, dir)
		defer stores[i].Close()
	}
	var wg sync.WaitGroup
	for i, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range reads {
				r := &usage.Read{ID: fmt.Sprintf("r_%d_%d", i, j), Time: time.Now(), Surface: usage.SurfaceMCP}
				if err := s.LogReadRetrievals("recall", []string{"a", "b"}, "q", "u", "a", r); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if n := storeCount(t, stores[0], `SELECT count(*) FROM retrievals WHERE read_id IS NOT NULL`); n != procs*reads*2 {
		t.Errorf("retrievals with a read id = %d, want %d", n, procs*reads*2)
	}
}

// A read's usage write that finds the lock held past busy_timeout returns
// the busy error without retrying as a plain row, so the caller waits for
// the lock once, not twice. Before, `shmem query` printed its results
// only after both waits.
func TestLogRead_BusyWaitsOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out busy_timeout three times")
	}
	t.Setenv("SHMEM_USAGE", "on")
	s := newTestStore(t)
	other, err := sql.Open("sqlite", filepath.Join(s.dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, "ROLLBACK")

	// One busy wait on this machine, timed: a plain write, which has no
	// fallback. busy_timeout is 5 s, but SQLite's busy handler can sleep
	// past it on a loaded runner, so a fixed bound is flaky. A write that
	// waits once takes about this long; one that waits twice, about double.
	start := time.Now()
	if err := s.LogActivityWithStatus("recall", "succeeded", "u", "agent"); !sqlitedrv.IsBusy(err) {
		t.Fatalf("plain write under a held lock = %v, want a busy error", err)
	}
	once := time.Since(start)
	limit := once * 3 / 2

	r := &usage.Read{ID: "r_busy", Surface: usage.SurfaceCLI}
	for name, write := range map[string]func() error{
		"LogReadRetrievals": func() error { return s.LogReadRetrievals("recall", []string{"a"}, "q", "u", "agent", r) },
		"LogRead":           func() error { return s.LogRead("recall", "succeeded", "u", "agent", r) },
	} {
		start := time.Now()
		err := write()
		if took := time.Since(start); took > limit {
			t.Errorf("%s took %v under a held lock, want under %v (1.5 × one busy wait, %v)",
				name, took.Round(time.Millisecond), limit.Round(time.Millisecond), once.Round(time.Millisecond))
		}
		if !sqlitedrv.IsBusy(err) {
			t.Errorf("%s = %v, want a busy error", name, err)
		}
	}
}
