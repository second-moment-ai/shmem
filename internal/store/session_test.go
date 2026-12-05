package store

import (
	"os"
	"path/filepath"
	"reflect"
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
func TestNeighbors_CaptureOrderNotArrivalOrder(t *testing.T) {
	s := newTestStore(t)
	addSessionFact(t, s, "third", "A", 3)
	addSessionFact(t, s, "first", "A", 1)
	addSessionFact(t, s, "second", "A", 2)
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
	for _, q := range []string{
		`DROP TRIGGER fact_session_ai`, `DROP TRIGGER fact_session_ad`,
		`DROP TRIGGER fact_session_au`, `DROP TABLE fact_session`,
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
	if got, want := neighborIDs(t, s, "a1", 5), []string{"a1", "a2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("neighbours after backfill = %v, want %v", got, want)
	}
	var v int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 4 {
		t.Errorf("user_version = %d, want 4: fact_session must not need a schema bump", v)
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
		for _, q := range []string{
			`DROP TRIGGER fact_session_ai`, `DROP TRIGGER fact_session_ad`,
			`DROP TRIGGER fact_session_au`, `DROP TABLE fact_session`,
		} {
			if _, err := st.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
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
