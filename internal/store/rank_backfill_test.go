package store

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// setBackfillTimes sets the backfill's package variables for one test:
// the quiet gap, the quiet time that makes batches large, the busy and
// idle batch targets, the longest wait without a batch, and the poll.
func setBackfillTimes(t *testing.T, gap, long, busy, idle, maxWait, poll time.Duration) {
	t.Helper()
	saved := []time.Duration{RankIndexIdleGap, RankIndexIdleLong, RankIndexBusyBatch, RankIndexIdleBatch, RankIndexMaxWait, RankIndexIdlePoll}
	RankIndexIdleGap, RankIndexIdleLong, RankIndexBusyBatch, RankIndexIdleBatch, RankIndexMaxWait, RankIndexIdlePoll = gap, long, busy, idle, maxWait, poll
	t.Cleanup(func() {
		RankIndexIdleGap, RankIndexIdleLong, RankIndexBusyBatch, RankIndexIdleBatch, RankIndexMaxWait, RankIndexIdlePoll = saved[0], saved[1], saved[2], saved[3], saved[4], saved[5]
	})
}

// fakeClock replaces rankClock with one the test moves by hand.
func fakeClock(t *testing.T) func(time.Duration) {
	t.Helper()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	saved := rankClock
	rankClock = func() time.Time { return now }
	t.Cleanup(func() { rankClock = saved })
	return func(d time.Duration) { now = now.Add(d) }
}

// newTestBackfill returns a backfill for dir that the test steps by hand.
func newTestBackfill(t *testing.T, dir string) *rankBackfill {
	t.Helper()
	b := &rankBackfill{dir: dir, act: activityFor(dir), lastSeq: -1}
	t.Cleanup(func() {
		if b.st != nil {
			b.st.Close()
		}
	})
	return b
}

// The backfill of a long-running process indexes a store that predates
// the index to the end while nothing else uses it, then stops cleanly.
func TestRankBackfill_IndexesOlderStoreWhenIdle(t *testing.T) {
	setBackfillTimes(t, 5*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, time.Second, 10*time.Millisecond)
	const old = 2*rankIndexBatch + 7
	dir := olderStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stop := StartRankBackfill(dir)
	stop2 := StartRankBackfill(dir) // a second caller shares it
	if a := activityFor(dir); a.bfRefs != 2 {
		t.Errorf("backfills for one store: refs %d, want one shared by 2 callers", a.bfRefs)
	}
	deadline := time.Now().Add(20 * time.Second)
	for backlog(t, s) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("backlog still %d after 20s", backlog(t, s))
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	if activityFor(dir).bf == nil {
		t.Error("the first stop ended a backfill another caller still holds")
	}
	stop2()
	stop2() // idempotent
	if activityFor(dir).bf != nil {
		t.Error("backfill still registered after every caller stopped it")
	}
	st, err := s.TermStats([]string{"step"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Docs != old || st.DF["step"] != old {
		t.Errorf("TermStats = %+v, want every fact counted once (%d)", st, old)
	}
}

// The backfill runs only once the store has been quiet in this process
// for the gap, one batch per step: small while use is recent, large once
// the store has been quiet for longer, so a foreground operation waits
// for at most one batch.
func TestRankBackfill_YieldsToThisProcess(t *testing.T) {
	setBackfillTimes(t, time.Second, 10*time.Second, time.Nanosecond, time.Nanosecond, time.Hour, time.Minute)
	advance := fakeClock(t)
	const old = 200
	dir := olderStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := newTestBackfill(t, dir)

	backlog(t, s) // a read: the store was just used
	if d := b.step(); d != time.Second {
		t.Errorf("step right after a read waits %s, want the gap", d)
	}
	// An operation in progress, however long ago it started, holds it off.
	s.mu.RLock()
	advance(time.Hour)
	if d := b.step(); d != RankIndexIdleGap {
		t.Errorf("step during an operation waits %s, want the gap", d)
	}
	s.mu.RUnlock()
	if n := backlog(t, s); n != old {
		t.Fatalf("backlog = %d after steps while busy, want %d untouched", n, old)
	}

	// Quiet for the gap but not for long: a small batch (one fact, with
	// no measurement yet) and a long rest.
	advance(time.Second)
	d := b.step()
	if n := backlog(t, s); n != old-1 {
		t.Fatalf("backlog after a busy step = %d, want %d: one fact", n, old-1)
	}
	if want := time.Duration(float64(time.Millisecond) * (1/RankIndexBusyShare - 1)); d < want/1000 {
		t.Errorf("rest after a busy batch = %s, want about %.0f times the batch", d, 1/RankIndexBusyShare-1)
	}
	// Quiet for long: the busy batch's word counts are merged first,
	// then a large batch runs.
	advance(10 * time.Second)
	b.step()
	var pending int
	if err := s.db.QueryRow(`SELECT value FROM rank_index WHERE name = 'pending'`).Scan(&pending); err != nil || pending != 0 {
		t.Errorf("pending after an idle step = %d (%v), want merged", pending, err)
	}
	advance(10 * time.Second)
	b.step()
	if n := backlog(t, s); n != old-1-rankDirectDF {
		t.Errorf("backlog after an idle step = %d, want %d: a large first batch", n, old-1-rankDirectDF)
	}
	// A foreground write resets the quiet clock.
	addFactAt(t, s, "new", "a new note", time.Now())
	before := backlog(t, s)
	if d := b.step(); d <= 0 || d > time.Second {
		t.Errorf("step after a write waits %s, want up to the gap", d)
	}
	if n := backlog(t, s); n != before {
		t.Errorf("backlog %d → %d: a step ran right after a write", before, n)
	}
}

// Writes that never leave a quiet gap do not stop the backfill: after
// RankIndexMaxWait without a batch it runs a small one anyway.
func TestRankBackfill_ProgressUnderConstantWrites(t *testing.T) {
	setBackfillTimes(t, time.Second, 10*time.Second, time.Nanosecond, time.Nanosecond, 3*time.Second, time.Minute)
	advance := fakeClock(t)
	const old = 100
	dir := olderStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := newTestBackfill(t, dir)
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	batches := 0
	for i := range 40 {
		// A write every half gap, from this process and another.
		addFactAt(t, s, fmt.Sprintf("w%02d", i), "a write", ts)
		advance(RankIndexIdleGap / 2)
		before := backlog(t, s)
		d := b.step()
		if d <= 0 || d > RankIndexMaxWait {
			t.Fatalf("step %d waits %s, want at most RankIndexMaxWait", i, d)
		}
		if n := backlog(t, s); n < before {
			batches++
			// The rest after a batch follows the time the batch took by
			// the backfill's clock. That clock stood still, so the rest
			// is the least there is, however long the batch really took.
			if d != time.Millisecond {
				t.Errorf("step %d rests %s after a batch that took no time on the backfill's clock, want 1ms", i, d)
			}
		}
	}
	// 40 steps half a gap apart span 20 gaps (20 s): a batch every 3 s.
	if batches < 5 || batches > 7 {
		t.Errorf("%d batches in 20 s of constant writes, want one per RankIndexMaxWait (6)", batches)
	}
}

// Writes leave their word counts in term_df_pending; the backfill merges
// them into term_df once the store is idle, and the counts readers see
// do not change.
func TestRankBackfill_MergesPendingWhenIdle(t *testing.T) {
	setBackfillTimes(t, time.Second, 10*time.Second, time.Hour, time.Hour, time.Hour, time.Minute)
	advance := fakeClock(t)
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := range 5 {
		addFactAt(t, s, fmt.Sprintf("f%d", i), fmt.Sprintf("note %d about merging words", i), ts)
	}
	pending := func() (n int64) {
		if err := s.db.QueryRow(`SELECT value FROM rank_index WHERE name = 'pending'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if p := pending(); p != 5 {
		t.Fatalf("pending after 5 one-fact writes = %d, want 5", p)
	}
	before, err := s.TermStats([]string{"merging", "note", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if before.DF["merging"] != 5 || before.Docs != 5 {
		t.Fatalf("TermStats before the merge = %+v, want merging in 5 of 5", before)
	}
	b := newTestBackfill(t, dir)
	advance(time.Hour)
	b.step() // notes the newest arrival
	advance(time.Second)
	b.step() // quiet, but not for long: leaves a small pending set
	if p := pending(); p != 5 {
		t.Errorf("pending after a busy step = %d, want 5 left for an idle one", p)
	}
	advance(10 * time.Second)
	b.step()
	if p := pending(); p != 0 {
		t.Errorf("pending after an idle step = %d, want merged", p)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM term_df_pending`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("term_df_pending holds %d rows (%v), want none", rows, err)
	}
	after, err := s.TermStats([]string{"merging", "note", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(before.DF, after.DF) || before.Docs != after.Docs || before.AvgWords != after.AvgWords {
		t.Errorf("TermStats changed across the merge: %+v then %+v", before, after)
	}
}

// Across processes the backfill neither waits for another connection's
// write lock nor runs while another process is writing.
func TestRankBackfill_YieldsToOtherProcesses(t *testing.T) {
	setBackfillTimes(t, time.Second, 10*time.Second, 25*time.Millisecond, 25*time.Millisecond, time.Hour, time.Minute)
	advance := fakeClock(t)
	const old = 50
	dir := olderStore(t, old)
	other, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db")+"?"+busyTimeoutPragma)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	count := func() int {
		var n int
		if err := other.QueryRow(`SELECT count(*) FROM fact_arrivals
			WHERE seq > (SELECT value FROM rank_index WHERE name = 'high')
			   OR seq <= (SELECT value FROM rank_index WHERE name = 'low')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	b := newTestBackfill(t, dir)
	advance(time.Hour)
	b.step() // opens its handle, notes the newest arrival
	advance(time.Second)

	// Another process holds the write lock: the step gives up at once
	// rather than waiting out busy_timeout (5 s).
	ctx := context.Background()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	d := b.step()
	if took := time.Since(start); took > time.Second {
		t.Errorf("step waited %s for another process's write lock", took)
	}
	if d != time.Second {
		t.Errorf("step behind a held lock waits %s, want the gap", d)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if n := count(); n != old {
		t.Fatalf("backlog = %d, want %d: nothing indexed behind the lock", n, old)
	}
	// The connection's busy_timeout is back for its next user.
	var timeout int
	if err := b.st.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Errorf("busy_timeout after a skipped batch = %d (%v), want 5000", timeout, err)
	}

	// Another process writes a fact: wait until it too has been quiet.
	rawWrite(t, other, "theirs", "written elsewhere", "")
	if d := b.step(); d != time.Second {
		t.Errorf("step after another process's write waits %s, want the gap", d)
	}
	if n := count(); n != old+1 {
		t.Fatalf("backlog = %d, want %d: nothing indexed right after a write", n, old+1)
	}
	advance(time.Second)
	b.step()
	if n := count(); n != old {
		t.Errorf("backlog = %d after the quiet gap, want %d: their arrival indexed first", n, old)
	}
}

// A read-only store has nothing for the backfill to do: it ends.
func TestRankBackfill_ReadOnlyStoreEnds(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	setBackfillTimes(t, time.Millisecond, time.Second, 25*time.Millisecond, 25*time.Millisecond, time.Hour, time.Minute)
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addFactAt(t, st, "a", "a note", time.Now())
	})
	b := newTestBackfill(t, dir)
	time.Sleep(2 * time.Millisecond)
	if d := b.step(); d != backfillDone {
		t.Errorf("step on a read-only store = %s, want done", d)
	}
}

// addPending writes n facts in batches small enough to leave their words
// in term_df_pending, starting at fact number from.
func addPending(t *testing.T, s *FactStore, from, n int) {
	t.Helper()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for n > 0 {
		k := min(n, rankDirectDF-1)
		var facts []types.Fact
		for i := range k {
			facts = append(facts, types.Fact{
				ID:      types.FactID(fmt.Sprintf("p%05d", from+i)),
				Content: fmt.Sprintf("pending fact %d about merging words", from+i), Source: types.SourceLLM, Timestamp: ts,
			})
		}
		if err := s.AddBatch(facts); err != nil {
			t.Fatal(err)
		}
		from, n = from+k, n-k
	}
}

// setSpawner registers f as the backfill spawner for one test.
func setSpawner(t *testing.T, f func(string), gap time.Duration) {
	t.Helper()
	savedGap := RankBackfillSpawnGap
	RankBackfillSpawnGap = gap
	SetRankBackfillSpawner(f)
	t.Cleanup(func() {
		SetRankBackfillSpawner(nil)
		RankBackfillSpawnGap = savedGap
	})
}

// A write in a process with no backfill asks the spawner for one once
// rankPendingMerge facts are pending, at most once per spawn gap, and
// not while this process runs a backfill or another holds the drain lock.
func TestRankBackfill_WriteRequestsSpawn(t *testing.T) {
	var calls []string
	setSpawner(t, func(dir string) { calls = append(calls, dir) }, time.Hour)
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addPending(t, s, 0, rankPendingMerge-1)
	if len(calls) != 0 {
		t.Fatalf("spawn requested below rankPendingMerge: %v", calls)
	}
	addPending(t, s, rankPendingMerge, 1)
	abs, _ := filepath.Abs(dir)
	if len(calls) != 1 || calls[0] != abs {
		t.Fatalf("spawn requests at rankPendingMerge = %v, want [%s]", calls, abs)
	}
	addPending(t, s, rankPendingMerge+1, 1)
	if len(calls) != 1 {
		t.Fatalf("second request within the spawn gap: %v", calls)
	}

	// The gap past, a running drain still stops a request.
	os.Remove(filepath.Join(dir, rankBackfillStamp))
	release := lockRankBackfill(filepath.Join(dir, rankBackfillLock))
	if release == nil {
		t.Fatal("drain lock unexpectedly held")
	}
	addPending(t, s, rankPendingMerge+2, 1)
	release()
	if len(calls) != 1 {
		t.Fatalf("request while a drain runs: %v", calls)
	}

	// So does this process's own backfill.
	stop := StartRankBackfill(dir)
	addPending(t, s, rankPendingMerge+3, 1)
	stop()
	if len(calls) != 1 {
		t.Fatalf("request while this process runs a backfill: %v", calls)
	}
	addPending(t, s, rankPendingMerge+4, 1)
	if len(calls) != 2 {
		t.Fatalf("no request once neither runs: %v", calls)
	}
}

// DrainRankBackfill merges what is pending, in time-bounded steps, and
// returns once there is nothing left to do; a second drain of the same
// store returns at once while the first holds the lock.
func TestDrainRankBackfill_MergesAndReturns(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addPending(t, s, 0, rankPendingMerge+10)
	before, err := s.TermStats([]string{"merging", "pending", "absent"})
	if err != nil {
		t.Fatal(err)
	}

	release := lockRankBackfill(filepath.Join(dir, rankBackfillLock))
	start := time.Now()
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("drain with the lock held took %s, want an immediate return", d)
	}
	release()

	done := make(chan error, 1)
	go func() { done <- DrainRankBackfill(dir) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("drain did not return")
	}
	var pending int64
	if err := s.db.QueryRow(`SELECT value FROM rank_index WHERE name = 'pending'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Errorf("pending after the drain = %d, want 0", pending)
	}
	after, err := s.TermStats([]string{"merging", "pending", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(before.DF, after.DF) || before.Docs != after.Docs {
		t.Errorf("TermStats changed across the drain: %+v then %+v", before, after)
	}
}

// A drain leaves no write behind it. A write that commits while the drain
// holds its lock asks for no drain, so the drain looks again after
// releasing it and does that work itself; and once it has returned, the
// next write asks for a drain at once, not RankBackfillSpawnGap after the
// request that started this one.
func TestDrainRankBackfill_LeavesNoTail(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	var calls int
	setSpawner(t, func(string) { calls++ }, time.Hour)
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pending := func() int64 {
		t.Helper()
		var n int64
		if err := s.db.QueryRow(`SELECT value FROM rank_index WHERE name = 'pending'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	addPending(t, s, 0, rankPendingMerge)
	if calls != 1 {
		t.Fatalf("spawn requests = %d, want 1", calls)
	}
	// The next chunk of an import commits while the drain, having found
	// nothing more, still holds its lock.
	next := 1000
	rankDrainDrained = func() {
		if next == 1000 {
			addPending(t, s, next, rankPendingMerge)
			next++
		}
	}
	t.Cleanup(func() { rankDrainDrained = nil })
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if rankBackfillLocks && calls != 1 {
		t.Errorf("spawn requests while the drain held its lock = %d, want 1", calls)
	}
	if n := pending(); n != 0 {
		t.Errorf("pending after the drain = %d, want 0: it left a write that landed under its lock", n)
	}

	// Within the spawn gap of the first request, a new write still gets a
	// drain.
	addPending(t, s, 5000, rankPendingMerge)
	if calls != 2 {
		t.Errorf("spawn requests after the drain returned = %d, want 2", calls)
	}
}

// setIndexedHook registers f as the indexed hook for the test.
func setIndexedHook(t *testing.T, f func(string)) {
	t.Helper()
	SetRankIndexedHook(f)
	t.Cleanup(func() { SetRankIndexedHook(nil) })
}

// A drain that indexes an older store to the end calls the indexed hook
// once, with the store's directory, after the last fact is indexed. A
// drain of the store already indexed calls it again, once.
func TestDrainRankBackfill_CallsIndexedHookWhenDone(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	dir := olderStore(t, rankIndexBatch+7)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var calls []string
	var leftAtCall []int
	setIndexedHook(t, func(d string) {
		calls = append(calls, d)
		leftAtCall = append(leftAtCall, backlog(t, s))
	})
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != dir || leftAtCall[0] != 0 {
		t.Fatalf("hook calls %q with backlogs %v, want one for %s with nothing left", calls, leftAtCall, dir)
	}
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Errorf("hook calls %q after a second drain, want 2", calls)
	}
}

// With background builds off the old facts wait for index-build, so the
// store is not done and the backfill never calls the hook.
func TestDrainRankBackfill_NoIndexedHookWithBuildsOff(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	SetRankBackgroundBuilds(0)
	t.Cleanup(func() { SetRankBackgroundBuilds(1) })
	dir := olderStore(t, 7)
	calls := 0
	setIndexedHook(t, func(string) { calls++ })
	b := newTestBackfill(t, dir)
	b.detached = true
	for range 20 {
		b.step()
	}
	if calls != 0 {
		t.Errorf("hook called %d times with old facts left", calls)
	}
}

// The idle backfill of a long-running process calls the hook once, not
// at every look after the store is done.
func TestRankBackfill_IndexedHookOnce(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, time.Second, 5*time.Millisecond)
	dir := olderStore(t, 7)
	var mu sync.Mutex
	calls := 0
	setIndexedHook(t, func(string) { mu.Lock(); calls++; mu.Unlock() })
	stop := StartRankBackfill(dir)
	deadline := time.Now().Add(20 * time.Second)
	for {
		mu.Lock()
		n := calls
		mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // many more polls
	stop()
	if calls != 1 {
		t.Errorf("hook called %d times, want once", calls)
	}
}

// A store large enough for the background build (the paced batches of
// build, as an older store of any size takes) calls the hook once the
// build is done.
func TestDrainRankBackfill_IndexedHookAfterBuild(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	saved := RankBuildMinBacklog
	RankBuildMinBacklog = 10
	t.Cleanup(func() { RankBuildMinBacklog = saved })
	dir := olderStore(t, rankIndexBatch+7)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var leftAtCall []int
	setIndexedHook(t, func(string) { leftAtCall = append(leftAtCall, backlog(t, s)) })
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if len(leftAtCall) != 1 || leftAtCall[0] != 0 {
		t.Errorf("hook calls with backlogs %v, want one with nothing left", leftAtCall)
	}
}

// Session tracking left to backfill is not done: no hook until it is.
func TestRankBackfill_NoIndexedHookWithSessionsLeft(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, time.Second, 5*time.Millisecond)
	dir := olderStore(t, 7)
	calls := 0
	setIndexedHook(t, func(string) { calls++ })
	b := newTestBackfill(t, dir)
	b.detached = true
	b.step() // opens the store, whose Open finishes the small session backfill
	if _, err := b.st.db.Exec(`DELETE FROM fact_session_backfill; INSERT INTO fact_session_backfill(done_rid) VALUES (0)`); err != nil {
		t.Fatal(err)
	}
	calls = 0
	for range 20 {
		b.step()
	}
	if calls != 0 {
		t.Errorf("hook called %d times with session tracking left", calls)
	}
	if _, err := b.st.db.Exec(`DELETE FROM fact_session_backfill`); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		b.step()
	}
	if calls != 1 {
		t.Errorf("hook called %d times once session tracking was done, want once", calls)
	}
}

// Old facts the user kept out of the build (never) count as done.
func TestDrainRankBackfill_IndexedHookAfterNever(t *testing.T) {
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	dir := olderStore(t, 7)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetRankBuildNever(true); err != nil {
		t.Fatal(err)
	}
	calls := 0
	setIndexedHook(t, func(string) { calls++ })
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || backlog(t, s) == 0 {
		t.Errorf("hook calls %d, backlog %d; want one call with the old facts left", calls, backlog(t, s))
	}
}
