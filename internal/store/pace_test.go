package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// One open spends one budget across every paced backfill, not one budget
// each: with fact_session and the log ts_ms backfill both pending and
// both far from done, the open takes about the budget, and the ts_ms
// backfill, which runs after fact_session's, gets nothing once the budget
// is spent.
func TestOpenBudgetSharedAcrossBackfills(t *testing.T) {
	const budget = 300 * time.Millisecond
	pace(t, 1, 20*time.Millisecond, budget)
	logTsPace(t, 1, 20*time.Millisecond, budget)

	ids := make([]string, 60)
	for i := range ids {
		ids[i] = fmt.Sprintf("f%02d", i)
	}
	dir := storeWithPendingBackfill(t, ids)
	raw, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 60; i++ {
		if _, err := raw.Exec(`INSERT INTO activity_log(event_type) VALUES ('recall')`); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`UPDATE activity_log SET ts_ms = NULL`,
		`INSERT OR REPLACE INTO log_ts_backfill(tbl, done_rid) VALUES ('activity_log', 0)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	start := time.Now()
	s := mustOpen(t, dir)
	elapsed := time.Since(start)
	// Each backfill alone would spend the whole budget; two would take
	// twice it. Slack covers the schema probes and one batch.
	if elapsed > budget+150*time.Millisecond {
		t.Errorf("open took %v, want about the shared budget %v", elapsed, budget)
	}
	if n := len(sessionRows(t, s)); n == 0 || n == len(ids) {
		t.Errorf("fact_session rows after one open = %d, want some but not all of %d", n, len(ids))
	}
	var filled int
	if err := s.db.QueryRow(`SELECT count(*) FROM activity_log WHERE ts_ms IS NOT NULL`).Scan(&filled); err != nil {
		t.Fatal(err)
	}
	if filled != 0 {
		t.Errorf("ts_ms backfill ran %d rows after fact_session spent the budget", filled)
	}
}

// countPaceSleeps counts the yields slept from now to the end of the test.
func countPaceSleeps(t *testing.T) *int {
	t.Helper()
	n := new(int)
	orig := paceSleep
	t.Cleanup(func() { paceSleep = orig })
	paceSleep = func(time.Duration) { *n++ }
	return n
}

// The ts_ms backfill stops once no table has work left: two tables
// filled in one batch each take one yield, between them, and none after
// (not one more to find there is nothing left, nor one for a prune with
// nothing due).
func TestPace_BackfillStopsWhenDone(t *testing.T) {
	logTsPace(t, 1000, time.Millisecond, time.Minute)
	dir := oldLogStore(t, 10, 10)
	sleeps := countPaceSleeps(t)
	mustOpen(t, dir).Close()
	if *sleeps != 1 {
		t.Errorf("yields = %d, want 1 (between the two tables' batches)", *sleeps)
	}
}

// The prune yields only between batches that each have rows to delete:
// not after a partial batch when the next table has nothing due, nor
// after a full batch that took the table's last rows.
func TestPace_PruneSkipsTablesWithNothingDue(t *testing.T) {
	day := 24 * time.Hour
	dir := newPruneStore(t)
	seedLogRows(t, dir, 10*day, 400*day)
	s := mustOpen(t, dir)
	// Only activity_log has rows past retention; two of them, so a
	// batch of two takes them all at once.
	for _, q := range []string{
		`DELETE FROM retrievals`, `DELETE FROM hook_runs`, `DELETE FROM sessions`,
		`INSERT INTO activity_log(event_type, ts_ms) VALUES ('insert', ` +
			fmt.Sprint(pruneBase.Add(-500*day).UnixMilli()) + `)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	prunePace(t, pruneBase, 2, time.Millisecond, time.Minute)
	sleeps := countPaceSleeps(t)
	mustOpen(t, dir).Close()
	if *sleeps != 0 {
		t.Errorf("yields = %d, want 0 (one working batch, nothing due after it)", *sleeps)
	}
	if n := logRowCounts(t, dir); n[0] != 1 {
		t.Errorf("activity_log rows left = %d, want 1", n[0])
	}
}
