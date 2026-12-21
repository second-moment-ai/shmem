package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

var sessionBase = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

// addSessionFact adds a fact captured minute minutes after sessionBase in
// session ("" for none).
func addSessionFact(t *testing.T, s *FactStore, id, session string, minute int) {
	t.Helper()
	var meta map[string]string
	if session != "" {
		meta = map[string]string{"session_id": session}
	}
	f := types.Fact{ID: types.FactID(id), Content: id, Source: types.SourceUser,
		Timestamp: sessionBase.Add(time.Duration(minute) * time.Minute), Metadata: meta}
	if err := s.Add(f); err != nil {
		t.Fatal(err)
	}
}

func neighborIDs(t *testing.T, s *FactStore, id string, window int) []string {
	t.Helper()
	ids, err := s.Neighbors(types.FactID(id), window)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// Two sessions captured at the same time interleave by timestamp. A fact's
// neighbours are the facts of its own session, in capture order, not
// whatever the other session wrote in between.
func TestNeighbors_StayInSession(t *testing.T) {
	s := newTestStore(t)
	for i, id := range []string{"a1", "b1", "a2", "b2", "a3", "b3", "a4"} {
		session := "A"
		if id[0] == 'b' {
			session = "B"
		}
		addSessionFact(t, s, id, session, i)
	}
	if got, want := neighborIDs(t, s, "a2", 1), []string{"a1", "a2", "a3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours of a2 = %v, want %v", got, want)
	}
	if got, want := neighborIDs(t, s, "b1", 5), []string{"b1", "b2", "b3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours of b1 = %v, want %v", got, want)
	}
}

// A fact without a session keeps the old behaviour: its neighbours in time
// across the store.
func TestNeighbors_NoSessionUsesTime(t *testing.T) {
	s := newTestStore(t)
	addSessionFact(t, s, "a1", "A", 0)
	addSessionFact(t, s, "loose", "", 1)
	addSessionFact(t, s, "b1", "B", 2)
	if got, want := neighborIDs(t, s, "loose", 1), []string{"a1", "loose", "b1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours of a sessionless fact = %v, want %v", got, want)
	}
}

// Capture order is the capturing machine's clock, not the order this store
// received the facts: a fact pulled late from another machine still sorts
// into its place in the session.
//
// The other session's fact sits between them in time, so this fails if the
// answer came from the time-based fallback rather than the session index.
func TestNeighbors_CaptureOrderNotArrivalOrder(t *testing.T) {
	s := newTestStore(t)
	addSessionFact(t, s, "third", "A", 6)
	addSessionFact(t, s, "first", "A", 2)
	addSessionFact(t, s, "other", "B", 5)
	addSessionFact(t, s, "second", "A", 4)
	if got, want := neighborIDs(t, s, "second", 5), []string{"first", "second", "third"}; !reflect.DeepEqual(got, want) {
		t.Errorf("session order = %v, want %v", got, want)
	}
}

// fact_session is kept in step by triggers, so a write that knows nothing
// about it (an older binary's plain INSERT) is still indexed, a delete
// drops its row, and metadata that is not valid JSON neither fails the
// write nor gets a row.
func TestFactSession_TriggersFollowRawWrites(t *testing.T) {
	s := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
			('raw', 'raw', 'user', '2026-03-01T09:00:00Z', '{"session_id":"S"}')`,
		`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
			('bad', 'bad', 'user', '2026-03-01T09:01:00Z', 'not json')`,
		`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
			('empty', 'empty', 'user', '2026-03-01T09:02:00Z', '{"session_id":""}')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("raw insert: %v", err)
		}
	}
	rows := func() map[string]string {
		t.Helper()
		r, err := s.db.Query(`SELECT f.id, x.session FROM fact_session x JOIN facts f ON f.rowid = x.rid`)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		out := map[string]string{}
		for r.Next() {
			var id, sess string
			if err := r.Scan(&id, &sess); err != nil {
				t.Fatal(err)
			}
			out[id] = sess
		}
		return out
	}
	if got, want := rows(), map[string]string{"raw": "S"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fact_session rows = %v, want %v", got, want)
	}
	if _, err := s.Delete("raw"); err != nil {
		t.Fatal(err)
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("fact_session rows after delete = %v, want none", got)
	}
}

// A store upgraded from one without fact_session gets its existing facts
// indexed on the first open, and the schema version does not move, so
// older binaries still open it.
func TestFactSession_BackfillWithoutVersionBump(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addSessionFact(t, s, "a1", "A", 0)
	addSessionFact(t, s, "b1", "B", 1)
	addSessionFact(t, s, "a2", "A", 2)
	dropFactSession(t, s)
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, want := neighborIDs(t, s, "a1", 5), []string{"a1", "a2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours after backfill = %v, want %v", got, want)
	}
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != CurrentSchemaVersion {
		t.Errorf("user_version = %d, want %d: fact_session must not need a schema bump", v, CurrentSchemaVersion)
	}
}

// A store too old to have fact_session, opened read-only, never runs the
// migration; its neighbours fall back to time.
func TestFactSession_ReadOnlyLegacyStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addSessionFact(t, st, "a1", "A", 0)
		addSessionFact(t, st, "b1", "B", 1)
		dropFactSession(t, st)
	})
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.ReadOnly() {
		t.Fatal("store should be read-only")
	}
	if got, want := neighborIDs(t, st, "a1", 5), []string{"a1", "b1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours on a legacy read-only store = %v, want %v", got, want)
	}
}

// dropFactSession removes fact_session and everything that goes with it,
// leaving s as a store from before it existed.
func dropFactSession(t *testing.T, s *FactStore) {
	t.Helper()
	for _, q := range []string{
		`DROP TRIGGER fact_session_ai`, `DROP TRIGGER fact_session_ad`,
		`DROP TRIGGER fact_session_au`, `DROP TABLE fact_session`,
		`DROP TABLE fact_session_backfill`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// sessionRows returns the ids of the facts that have a fact_session row.
func sessionRows(t *testing.T, s *FactStore) []string {
	t.Helper()
	r, err := s.db.Query(`SELECT f.id FROM fact_session x JOIN facts f ON f.rowid = x.rid ORDER BY x.rid`)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := scanIDs(r)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// The backfill runs in batches, each its own short transaction, so it
// never holds the write lock long, and it finishes by clearing its resume
// point.
func TestFactSession_BackfillInBatches(t *testing.T) {
	pace(t, 2, 0, time.Minute)

	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"f1", "f2", "f3", "f4", "f5", "f6", "f7"}
	for i, id := range ids {
		addSessionFact(t, s, id, "A", i)
	}
	addSessionFact(t, s, "loose", "", 10)
	dropFactSession(t, s)
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := sessionRows(t, s); !reflect.DeepEqual(got, ids) {
		t.Errorf("rows after batched backfill = %v, want %v", got, ids)
	}
	var pending int
	if err := s.db.QueryRow(`SELECT count(*) FROM fact_session_backfill`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Errorf("resume point still set after the backfill finished")
	}
	if missing, pending, err := factSessionState(s.db); err != nil || missing || pending {
		t.Errorf("factSessionState after backfill = %v, %v, %v; want false, false, nil", missing, pending, err)
	}
}

// A backfill that stopped partway resumes from its saved point on the next
// open: rowids it already covered are not read again.
func TestFactSession_BackfillResumes(t *testing.T) {
	pace(t, 2, 0, time.Minute)

	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"f1", "f2", "f3", "f4", "f5"} {
		addSessionFact(t, s, id, "A", i)
	}
	// As if a process had covered rowids 1 to 3 and then stopped. The rows
	// for those facts are removed, so a backfill that started over would
	// put them back.
	for _, q := range []string{
		`DELETE FROM fact_session`,
		`INSERT INTO fact_session_backfill(done_rid) VALUES (3)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, want := sessionRows(t, s), []string{"f4", "f5"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows after resume = %v, want %v", got, want)
	}
}

// pace sets the backfill's pacing for one test.
func pace(t *testing.T, batch int64, yield, budget time.Duration) {
	t.Helper()
	b, y, g, f, m := factSessionBatch, factSessionYield, openBudget, factSessionFirst, factSessionMaxBatch
	t.Cleanup(func() {
		factSessionBatch, factSessionYield, openBudget, factSessionFirst, factSessionMaxBatch = b, y, g, f, m
	})
	factSessionBatch, factSessionYield, openBudget = batch, yield, budget
}

// storeWithPendingBackfill returns the directory of a closed store holding
// ids in session A, with fact_session dropped so the next open backfills.
func storeWithPendingBackfill(t *testing.T, ids []string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		addSessionFact(t, s, id, "A", i)
	}
	dropFactSession(t, s)
	s.Close()
	return dir
}

// One open spends at most its budget backfilling and leaves the rest to
// later opens. Until the backfill finishes, neighbours come from time, so
// a session's not-yet-indexed facts are never silently left out.
func TestFactSession_BackfillBudgetPerOpen(t *testing.T) {
	pace(t, 1, 0, 0) // one batch of one rowid per open
	dir := storeWithPendingBackfill(t, []string{"f1", "f2", "f3"})
	open := func() *FactStore {
		t.Helper()
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	s := open()
	if got, want := sessionRows(t, s), []string{"f1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows after one budgeted open = %v, want %v", got, want)
	}
	// The anchor has a row, but its session's later facts don't yet.
	if got, want := neighborIDs(t, s, "f1", 5), []string{"f1", "f2", "f3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours during backfill = %v, want time-based %v", got, want)
	}
	s.Close()

	for range 3 {
		open().Close()
	}
	s = open()
	defer s.Close()
	if got, want := sessionRows(t, s), []string{"f1", "f2", "f3"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows after later opens = %v, want %v", got, want)
	}
	if missing, pending, err := factSessionState(s.db); err != nil || missing || pending {
		t.Errorf("backfill unfinished after later opens: %v, %v, %v", missing, pending, err)
	}
}

// Another process can write while a backfill runs, even one longer than the
// writer's busy timeout. Batches run back to back would hold the lock with
// gaps too short for SQLite's busy handler to catch, and the writer would
// fail at its busy timeout (with factSessionYield at 0 this test fails);
// the yield between batches lets it in.
func TestFactSession_BackfillLetsWritersIn(t *testing.T) {
	ids := make([]string, 12)
	for i := range ids {
		ids[i] = fmt.Sprintf("f%02d", i)
	}
	dir := storeWithPendingBackfill(t, ids)
	pace(t, 1, 150*time.Millisecond, time.Minute)
	// Each batch holds the lock 80 ms, as a batch over large facts does.
	factSessionBatchHook = func(int64) error { time.Sleep(80 * time.Millisecond); return nil }
	t.Cleanup(func() { factSessionBatchHook = nil })

	other, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db")+"?_busy_timeout=500")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	opened := make(chan error, 1)
	go func() {
		s, err := Open(dir)
		if err == nil {
			s.Close()
		}
		opened <- err
	}()
	time.Sleep(300 * time.Millisecond) // inside the backfill
	if _, err := other.Exec(`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
		('late', 'late', 'user', '2026-03-01T10:00:00Z', '{"session_id":"A"}')`); err != nil {
		t.Errorf("a write during the backfill failed: %v", err)
	}
	if err := <-opened; err != nil {
		t.Fatalf("open: %v", err)
	}
}

// A REPLACE conflict frees a rowid without the delete trigger; the fact
// that reuses it must not inherit the old fact's session.
func TestFactSession_RowidReuseClearsOldRow(t *testing.T) {
	s := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO facts(rowid, id, content, source, timestamp, metadata) VALUES
			(1, 'a', 'a', 'user', '2026-03-01T09:00:00Z', '{"session_id":"S"}')`,
		`INSERT OR REPLACE INTO facts(rowid, id, content, source, timestamp, metadata) VALUES
			(1, 'b', 'b', 'user', '2026-03-01T09:01:00Z', '{}')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if got := sessionRows(t, s); len(got) != 0 {
		t.Errorf("rows after rowid reuse = %v, want none", got)
	}
}

// Only a string session_id counts: a number is not the same session as its
// digits.
func TestFactSession_NonStringSessionIgnored(t *testing.T) {
	s := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
			('num', 'num', 'user', '2026-03-01T09:00:00Z', '{"session_id":5}')`,
		`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
			('str', 'str', 'user', '2026-03-01T09:01:00Z', '{"session_id":"5"}')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := sessionRows(t, s), []string{"str"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

// A store whose fact_session is complete stays on the session path when it
// is opened read-only.
func TestFactSession_ReadOnlyFinishedStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addSessionFact(t, st, "a1", "A", 0)
		addSessionFact(t, st, "b1", "B", 1)
		addSessionFact(t, st, "a2", "A", 2)
	})
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.ReadOnly() {
		t.Fatal("store should be read-only")
	}
	if got, want := neighborIDs(t, st, "a1", 5), []string{"a1", "a2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours on a read-only store = %v, want %v", got, want)
	}
}

// A backfill that fails (another process holding the lock past
// busy_timeout, say) does not fail the open: neighbours come from time until
// a later open finishes the backfill, and then from the session.
func TestFactSession_BackfillErrorDoesNotFailOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addSessionFact(t, s, "a1", "A", 0)
	addSessionFact(t, s, "b1", "B", 1)
	addSessionFact(t, s, "a2", "A", 2)
	dropFactSession(t, s)
	s.Close()

	factSessionBatchHook = func(int64) error { return errors.New("database is locked") }
	t.Cleanup(func() { factSessionBatchHook = nil })
	for range 2 { // the first open creates the schema, the second only resumes
		s, err = Open(dir)
		if err != nil {
			t.Fatalf("open with a failing backfill: %v", err)
		}
		if got, want := neighborIDs(t, s, "a1", 5), []string{"a1", "b1", "a2"}; !reflect.DeepEqual(got, want) {
			t.Errorf("neighbours while the backfill is pending = %v, want time-based %v", got, want)
		}
		s.Close()
	}

	factSessionBatchHook = nil
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, want := neighborIDs(t, s, "a1", 5), []string{"a1", "a2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours after the backfill = %v, want same-session %v", got, want)
	}
}

// A store whose fact_session schema is incomplete gets its triggers
// recreated, so triggers of an older shape do not survive the migration.
func TestFactSession_IncompleteSchemaRecreatesTriggers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TRIGGER fact_session_ai`,
		`CREATE TRIGGER fact_session_ai AFTER INSERT ON facts BEGIN SELECT 1; END`,
		`DROP TABLE fact_session_backfill`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addSessionFact(t, s, "a1", "A", 0)
	if got, want := sessionRows(t, s), []string{"a1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rows after insert = %v, want %v: the old trigger survived", got, want)
	}
}

// Session batches are sized by time, not count: after a small first batch
// each aims at about the time it is given, from the time per rowid of the
// one before, so a slow store's batches stay near the cap instead of
// running a fixed count for seconds. Within an open, the batches keep to
// about its budget too.
func TestFactSession_BatchesKeepToTimeCap(t *testing.T) {
	ids := make([]string, 400)
	for i := range ids {
		ids[i] = fmt.Sprintf("f%03d", i)
	}
	dir := storeWithPendingBackfill(t, ids)
	// 1 ms a rowid, as on a slow store; the count cap is far above what
	// fits in the time.
	pace(t, 10_000, 0, 0)
	factSessionFirst = 10
	var sizes []int64
	var took []time.Duration
	factSessionBatchHook = func(size int64) error {
		start := time.Now()
		time.Sleep(time.Duration(size) * time.Millisecond)
		sizes = append(sizes, size)
		took = append(took, time.Since(start))
		return nil
	}
	t.Cleanup(func() { factSessionBatchHook = nil })

	s, err := Open(dir) // budget 0: the first batch only
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(sizes) != 1 || sizes[0] != 10 {
		t.Fatalf("open's batches = %v, want one first batch of 10", sizes)
	}

	// An open with a 150 ms budget spends about that, in batches cut to
	// what is left of it.
	sizes, took = nil, nil
	openBudget = 150 * time.Millisecond
	start := time.Now()
	if err := backfillFactSession(s.db, newOpenPace()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 300*time.Millisecond || len(sizes) < 2 {
		t.Errorf("open's slice took %v in batches %v; want about its 150 ms budget, in more than one batch", d, sizes)
	}

	sizes, took = nil, nil
	ok, err := s.FinishSessionBackfill(context.Background(), 50*time.Millisecond, nil)
	if err != nil || !ok {
		t.Fatalf("FinishSessionBackfill = %v, %v", ok, err)
	}
	if len(sizes) < 3 {
		t.Fatalf("batches = %v, want several", sizes)
	}
	for i, n := range sizes[1:] {
		if n > 50 {
			t.Errorf("batch %d covered %d rowids (%v); want at most the 50 that fit in 50 ms", i+1, n, took[i+1])
		}
	}
	if sizes[1] < 20 {
		t.Errorf("second batch = %d rowids; want it grown toward the cap from the first", sizes[1])
	}
	if left, _ := s.SessionBackfillLeft(); left != 0 {
		t.Errorf("session backfill left %d, want 0", left)
	}
}

func sessionNeighborIDs(t *testing.T, s *FactStore, span int, ids ...string) map[string][]string {
	t.Helper()
	in := make([]types.FactID, len(ids))
	for i, id := range ids {
		in[i] = types.FactID(id)
	}
	got, err := s.SessionNeighbors(in, span)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for id, near := range got {
		out[string(id)] = []string{}
		for _, n := range near {
			out[string(id)] = append(out[string(id)], string(n))
		}
	}
	return out
}

// SessionNeighbors gives each fact's neighbours within its own session, in
// capture order, without the fact itself; a fact with no session, or not
// in the store, has no entry.
func TestSessionNeighbors(t *testing.T) {
	s := newTestStore(t)
	for i, id := range []string{"a1", "b1", "a2", "b2", "a3", "loose", "a4", "a5"} {
		session := "A"
		switch id[0] {
		case 'b':
			session = "B"
		case 'l':
			session = ""
		}
		addSessionFact(t, s, id, session, i)
	}
	got := sessionNeighborIDs(t, s, 1, "a3", "b1", "loose", "missing", "a3")
	want := map[string][]string{"a3": {"a2", "a4"}, "b1": {"b2"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("span 1 = %v, want %v", got, want)
	}
	if got, want := sessionNeighborIDs(t, s, 2, "a1"), (map[string][]string{"a1": {"a2", "a3"}}); !reflect.DeepEqual(got, want) {
		t.Errorf("span 2 from the session's first fact = %v, want %v", got, want)
	}
	if got := sessionNeighborIDs(t, s, 0, "a3"); len(got) != 0 {
		t.Errorf("span 0 = %v, want nothing", got)
	}
}

// Until the backfill finishes, a session's older facts may have no row, so
// SessionNeighbors answers nothing rather than a partial session.
func TestSessionNeighbors_PendingBackfill(t *testing.T) {
	s := newTestStore(t)
	addSessionFact(t, s, "a1", "A", 0)
	addSessionFact(t, s, "a2", "A", 1)
	if _, err := s.db.Exec(`INSERT INTO fact_session_backfill(done_rid) VALUES (0)`); err != nil {
		t.Fatal(err)
	}
	if got := sessionNeighborIDs(t, s, 5, "a1"); len(got) != 0 {
		t.Errorf("with the backfill pending = %v, want nothing", got)
	}
}

// The lookups SessionNeighbors (and Neighbors) run read indexes only: no table scan of
// facts or fact_session, so the cost per fact does not grow with the store.
func TestSessionNeighbors_Indexed(t *testing.T) {
	s := newTestStore(t)
	anchors := []sessionAnchor{{id: "x", rid: 1, ts: 1, session: "S"}, {id: "y", rid: 2, ts: 2, session: "T"}}
	spanQ, spanArgs := sessionSpanQuery(anchors, 5)
	for _, c := range []struct {
		q    string
		args []any
	}{
		{sessionAnchorQuery(2), []any{"x", "y"}},
		{spanQ, spanArgs},
		{sessionWindowSQL, []any{"S", 1, 1, 5, 1, 1, "S", 1, 1, 5}},
	} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+c.q, c.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		for _, d := range plan {
			for _, table := range []string{"SCAN facts ", "SCAN f ", "SCAN fact_session ", "SCAN s "} {
				if strings.HasPrefix(d+" ", table) {
					t.Errorf("plan scans a table: %q in %v", d, plan)
				}
			}
		}
	}
}

// SessionNeighbors batches its lookups in chunks of sessionLookupChunk
// facts; a call over more than one chunk answers for every fact, and a
// repeated id is answered once.
func TestSessionNeighbors_ManyChunks(t *testing.T) {
	s := newTestStore(t)
	n := 2*sessionLookupChunk + 7
	ids := make([]string, 0, n+1)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("f%03d", i)
		addSessionFact(t, s, id, "S", i)
		ids = append(ids, id)
	}
	ids = append(ids, ids[0])
	got := sessionNeighborIDs(t, s, 1, ids...)
	if len(got) != n {
		t.Fatalf("answered for %d facts, want %d", len(got), n)
	}
	for i := 0; i < n; i++ {
		var want []string
		if i > 0 {
			want = append(want, fmt.Sprintf("f%03d", i-1))
		}
		if i < n-1 {
			want = append(want, fmt.Sprintf("f%03d", i+1))
		}
		if id := fmt.Sprintf("f%03d", i); !reflect.DeepEqual(got[id], want) {
			t.Errorf("%s: neighbours %v, want %v", id, got[id], want)
		}
	}
}
