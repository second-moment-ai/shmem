package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// setBackfillTimes sets the backfill's package variables for one test.
func setBackfillTimes(t *testing.T, gap, batch, rest, poll time.Duration) {
	t.Helper()
	saved := []time.Duration{RankIndexIdleGap, RankIndexIdleBatch, RankIndexIdleRest, RankIndexIdlePoll}
	RankIndexIdleGap, RankIndexIdleBatch, RankIndexIdleRest, RankIndexIdlePoll = gap, batch, rest, poll
	t.Cleanup(func() {
		RankIndexIdleGap, RankIndexIdleBatch, RankIndexIdleRest, RankIndexIdlePoll = saved[0], saved[1], saved[2], saved[3]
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
	b := &rankBackfill{dir: dir, act: activityFor(dir), size: rankIndexMinBatch, lastSeq: -1}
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
	setBackfillTimes(t, 5*time.Millisecond, 25*time.Millisecond, time.Millisecond, 10*time.Millisecond)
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

// The backfill runs only once the store has been idle in this process for
// the gap, one batch per step, sized to the batch target, so a foreground
// operation waits for at most one batch.
func TestRankBackfill_YieldsToThisProcess(t *testing.T) {
	setBackfillTimes(t, time.Second, time.Hour, 10*time.Millisecond, time.Minute)
	advance := fakeClock(t)
	const old = 100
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
	if d := b.step(); d != time.Second {
		t.Errorf("step during an operation waits %s, want the gap", d)
	}
	s.mu.RUnlock()
	if n := backlog(t, s); n != old {
		t.Fatalf("backlog = %d after steps while busy, want %d untouched", n, old)
	}

	advance(time.Second)
	// The first idle look notes the newest arrival and waits a gap for
	// other processes' writes.
	if d := b.step(); d != time.Second {
		t.Errorf("first idle step waits %s, want the gap", d)
	}
	advance(time.Second)
	// With a tiny batch target, the next batch is sized down to one fact
	// from the time the first took per fact.
	RankIndexIdleBatch = time.Nanosecond
	if d := b.step(); d < RankIndexIdleRest {
		t.Errorf("step after a batch rests %s, want at least %s", d, RankIndexIdleRest)
	}
	if n := backlog(t, s); n != old-rankIndexMinBatch {
		t.Fatalf("backlog after one idle step = %d, want %d: one first batch", n, old-rankIndexMinBatch)
	}
	if b.size != 1 {
		t.Errorf("batch size after a tiny target = %d, want 1", b.size)
	}
	advance(time.Second) // the backlog read above was a use of the store
	b.step()
	if n := backlog(t, s); n != old-rankIndexMinBatch-1 {
		t.Errorf("backlog after a second step = %d, want %d: one fact", n, old-rankIndexMinBatch-1)
	}
	// A foreground write resets the idle clock.
	addFactAt(t, s, "new", "a new note", time.Now())
	before := backlog(t, s)
	if d := b.step(); d <= 0 || d > time.Second {
		t.Errorf("step after a write waits %s, want up to the gap", d)
	}
	if n := backlog(t, s); n != before {
		t.Errorf("backlog %d → %d: a step ran right after a write", before, n)
	}
}

// Across processes the backfill neither waits for another connection's
// write lock nor runs while another process is writing.
func TestRankBackfill_YieldsToOtherProcesses(t *testing.T) {
	setBackfillTimes(t, time.Second, 25*time.Millisecond, 10*time.Millisecond, time.Minute)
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
	setBackfillTimes(t, time.Millisecond, 25*time.Millisecond, time.Millisecond, time.Minute)
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addFactAt(t, st, "a", "a note", time.Now())
	})
	b := newTestBackfill(t, dir)
	time.Sleep(2 * time.Millisecond)
	if d := b.step(); d != backfillDone {
		t.Errorf("step on a read-only store = %s, want done", d)
	}
}
