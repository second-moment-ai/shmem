package store

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func arrivedIDs(t *testing.T, s *FactStore, seq int64, floor time.Time, limit int) ([]types.FactID, int64, bool) {
	t.Helper()
	facts, next, more, err := s.FactsArrivedAfter(seq, floor, limit, "", nil)
	if err != nil {
		t.Fatalf("FactsArrivedAfter: %v", err)
	}
	ids := make([]types.FactID, len(facts))
	for i, f := range facts {
		ids[i] = f.ID
	}
	return ids, next, more
}

func sameIDs(got []types.FactID, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if string(got[i]) != want[i] {
			return false
		}
	}
	return true
}

// Facts page in the order they arrived, whatever their timestamps: a
// fact dated in the future by a fast clock does not hide a correctly
// dated fact that arrives after it.
func TestFactsArrivedAfter_ArrivalOrderNotTimestamp(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	addFactAt(t, s, "future", "from a machine whose clock runs ahead", now.Add(time.Hour))
	ids, cursor, more := arrivedIDs(t, s, 0, time.Time{}, 10)
	if !sameIDs(ids, "future") || more {
		t.Fatalf("first page = %v (more %v), want [future]", ids, more)
	}
	addFactAt(t, s, "now", "correctly dated, written after", now)
	if ids, _, _ = arrivedIDs(t, s, cursor, time.Time{}, 10); !sameIDs(ids, "now") {
		t.Fatalf("after the future-dated fact = %v, want [now]", ids)
	}
}

// Facts that share a timestamp, or a second, are all returned across
// page boundaries.
func TestFactsArrivedAfter_PagesSameTimestamp(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"a", "b", "c"} {
		addFactAt(t, s, id, "batch "+id, ts)
	}
	var got []types.FactID
	var cursor int64
	for range 5 {
		ids, next, more := arrivedIDs(t, s, cursor, time.Time{}, 2)
		got, cursor = append(got, ids...), next
		if !more {
			break
		}
	}
	if !sameIDs(got, "a", "b", "c") {
		t.Fatalf("paged = %v, want [a b c]", got)
	}
	addFactAt(t, s, "d", "same second, written later", ts.Add(300*time.Millisecond))
	if ids, _, _ := arrivedIDs(t, s, cursor, time.Time{}, 2); !sameIDs(ids, "d") {
		t.Fatalf("after the cursor = %v, want [d]", ids)
	}
}

// Deleting the newest fact frees its rowid for the next insert; the
// arrival cursor still returns that next fact.
func TestFactsArrivedAfter_RowidReuse(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now()
	addFactAt(t, s, "old", "first", now)
	addFactAt(t, s, "newest", "deleted next", now)
	_, cursor, _ := arrivedIDs(t, s, 0, time.Time{}, 10)
	if _, err := s.Delete("newest"); err != nil {
		t.Fatal(err)
	}
	addFactAt(t, s, "event", "written after the delete", now)
	if ids, _, _ := arrivedIDs(t, s, cursor, time.Time{}, 10); !sameIDs(ids, "event") {
		t.Fatalf("after reuse = %v, want [event]", ids)
	}
}

// A floor skips facts stamped up to its second; once the walk ends the
// cursor is past them, so they are not scanned again.
func TestFactsArrivedAfter_Floor(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	addFactAt(t, s, "before", "older than the floor", base.Add(-time.Hour))
	addFactAt(t, s, "after", "inside the floor", base.Add(time.Hour))
	addFactAt(t, s, "late", "old, arrived last", base.Add(-2*time.Hour))
	ids, cursor, more := arrivedIDs(t, s, 0, base, 10)
	if !sameIDs(ids, "after") || more {
		t.Fatalf("floored = %v (more %v), want [after]", ids, more)
	}
	if ids, _, _ := arrivedIDs(t, s, cursor, time.Time{}, 10); len(ids) != 0 {
		t.Fatalf("after the floored walk = %v, want none", ids)
	}
}

// A cursor past every arrival the store has recorded comes from a store
// this one replaced; the cursor returned goes back.
func TestFactsArrivedAfter_CursorFromReplacedStore(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addFactAt(t, s, "a", "only fact", time.Now())
	ids, next, more := arrivedIDs(t, s, 500, time.Time{}, 10)
	if len(ids) != 0 || more || next != 1 {
		t.Fatalf("replaced = %v next %d more %v, want none, next 1", ids, next, more)
	}
}

// A store written before fact_arrivals existed is backfilled on open, in
// insertion order.
func TestFactArrivals_BackfillExistingCorpus(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	addFactAt(t, s, "first", "one", now)
	addFactAt(t, s, "second", "two", now.Add(-time.Hour))
	for _, stmt := range []string{
		`DROP TRIGGER fact_arrivals_ai`, `DROP TRIGGER fact_arrivals_ad`, `DROP TABLE fact_arrivals`,
		forgetSchemaSteps,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("teardown %q: %v", stmt, err)
		}
	}
	s.Close()

	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if ids, _, _ := arrivedIDs(t, s2, 0, time.Time{}, 10); !sameIDs(ids, "first", "second") {
		t.Fatalf("backfill = %v, want [first second]", ids)
	}
}

// The arrival epoch is fixed for a store and differs between stores, so
// a client can tell a replaced store from the one its cursor counts in.
func TestArrivalEpoch_StablePerStore(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.ArrivalEpoch()
	if err != nil || first == "" {
		t.Fatalf("epoch = %q, %v; want one", first, err)
	}
	s.Close()
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if again, _ := s.ArrivalEpoch(); again != first {
		t.Errorf("epoch changed on reopen: %q, then %q", first, again)
	}

	other, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if e, _ := other.ArrivalEpoch(); e == first {
		t.Errorf("two stores share the epoch %q", e)
	}
}

// A store too old to record arrivals, opened read-only, never runs the
// migration: FactsArrivedAfter says so, and the caller pages by timestamp.
func TestFactsArrivedAfter_ReadOnlyLegacyStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addFactAt(t, st, "a", "only fact", time.Now())
		for _, stmt := range []string{
			`DROP TRIGGER fact_arrivals_ai`, `DROP TRIGGER fact_arrivals_ad`,
			`DROP TABLE fact_arrivals`, `DROP TABLE fact_arrivals_epoch`,
		} {
			if _, err := st.db.Exec(stmt); err != nil {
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
	if _, _, _, err := st.FactsArrivedAfter(0, time.Time{}, 10, "", nil); !errors.Is(err, ErrNoArrivals) {
		t.Errorf("FactsArrivedAfter = %v, want ErrNoArrivals", err)
	}
	if e, err := st.ArrivalEpoch(); e != "" || err != nil {
		t.Errorf("ArrivalEpoch = %q, %v; want none", e, err)
	}
	if facts, err := st.FactsSince(time.Unix(0, 0), 10, ""); err != nil || len(facts) != 1 {
		t.Errorf("FactsSince = %d facts, %v; want the fact", len(facts), err)
	}
}

// A metadata filter applies before the limit, so a page holds only
// matching facts and the cursor walks the matching set alone.
func TestFactsArrivedAfter_Metadata(t *testing.T) {
	s := openTestStore(t)
	ts := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"none-0", "t1-1", "none-2", "none-3", "t1-4"} {
		if id[:2] == "t1" {
			addFactMeta(t, s, id, "on thread one", ts.Add(time.Duration(i)*time.Minute), map[string]string{"thread": "t1"})
		} else {
			addFactAt(t, s, id, "untagged", ts.Add(time.Duration(i)*time.Minute))
		}
	}
	filter := types.MetaFilter{"thread": {"t1"}}
	var got []types.FactID
	var cursor int64
	for range 5 {
		facts, next, more, err := s.FactsArrivedAfter(cursor, time.Time{}, 1, "", filter)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range facts {
			got = append(got, f.ID)
		}
		cursor = next
		if !more {
			break
		}
	}
	if !sameIDs(got, "t1-1", "t1-4") {
		t.Fatalf("paged = %v, want [t1-1 t1-4]", got)
	}
}

// Opening a store from before fact_arrivals while other processes open
// and write it at once: every open succeeds, waiting for the write lock
// rather than failing with SQLITE_BUSY, and the backfill runs once.
func TestMigrateFactArrivals_ConcurrentOpens(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		addFactAt(t, s, fmt.Sprintf("old-%03d", i), "written before arrivals", time.Now())
	}
	// Back to a store from before fact_arrivals.
	for _, stmt := range []string{
		`DROP TRIGGER fact_arrivals_ai`, `DROP TRIGGER fact_arrivals_ad`,
		`DROP TABLE fact_arrivals`, `DROP TABLE fact_arrivals_epoch`,
		forgetSchemaSteps,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	// One process keeps writing while the others open.
	stop := make(chan struct{})
	wrote := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				wrote <- nil
				return
			default:
			}
			if err := s.Add(types.NewFact(fmt.Sprintf("concurrent %d", i), types.SourceUser)); err != nil {
				wrote <- err
				return
			}
		}
	}()
	errs := make(chan error, 8)
	var opened []*FactStore
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := Open(dir)
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			opened = append(opened, o)
			mu.Unlock()
		}()
	}
	wg.Wait()
	close(stop)
	if err := <-wrote; err != nil {
		t.Errorf("write during the opens: %v", err)
	}
	close(errs)
	for err := range errs {
		t.Errorf("open during migration: %v", err)
	}
	for _, o := range opened {
		o.Close()
	}

	var facts, arrivals, epochs int
	if err := s.db.QueryRow(`SELECT count(*) FROM facts`).Scan(&facts); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM fact_arrivals`).Scan(&arrivals); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM fact_arrivals_epoch`).Scan(&epochs); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if arrivals != facts || epochs != 1 {
		t.Errorf("after the opens: %d facts, %d arrivals, %d epochs; want one arrival per fact and one epoch", facts, arrivals, epochs)
	}
}
