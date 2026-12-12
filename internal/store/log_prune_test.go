package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/usage"
)

var pruneBase = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// prunePace sets the prune's clock and pacing for one test.
func prunePace(t *testing.T, now time.Time, batch int64, yield, budget time.Duration) *time.Time {
	t.Helper()
	cur := now
	n, b, y, g := logPruneNow, logPruneBatch, logPruneYield, openBudget
	t.Cleanup(func() { logPruneNow, logPruneBatch, logPruneYield, openBudget = n, b, y, g })
	logPruneNow = func() time.Time { return cur }
	logPruneBatch, logPruneYield, openBudget = batch, yield, budget
	return &cur
}

// seedLogRows adds one row per table aged each of ages before pruneBase,
// and one activity_log row with no ts_ms.
func seedLogRows(t *testing.T, dir string, ages ...time.Duration) {
	t.Helper()
	s := mustOpen(t, dir)
	defer s.Close()
	for i, age := range ages {
		ms := pruneBase.Add(-age).UnixMilli()
		for _, q := range []string{
			`INSERT INTO activity_log(event_type, ts_ms) VALUES ('insert', ?)`,
			`INSERT INTO retrievals(fact_id, event_type, ts_ms) VALUES ('f', 'ask', ?)`,
			`INSERT INTO hook_runs(ts_ms, outcome) VALUES (?, 'saved')`,
		} {
			if _, err := s.db.Exec(q, ms); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.db.Exec(`INSERT OR REPLACE INTO sessions(session_id, first_seen, last_seen) VALUES (?, ?, ?)`,
			"s"+string(rune('a'+i))+age.String(), ms, ms); err != nil {
			t.Fatal(err)
		}
	}
	// A row the trigger cannot date: its timestamp does not parse.
	if _, err := s.db.Exec(`INSERT INTO activity_log(event_type, timestamp) VALUES ('insert', 'not a time')`); err != nil {
		t.Fatal(err)
	}
}

// logRowCounts is the row count of each pruned table, activity_log's
// undated row left out.
func logRowCounts(t *testing.T, dir string) [4]int {
	t.Helper()
	s := mustOpen(t, dir)
	defer s.Close()
	var out [4]int
	for i, tb := range logPruneTables {
		out[i] = storeCount(t, s, `SELECT count(*) FROM `+tb.table+` WHERE `+tb.col+` IS NOT NULL`)
	}
	if storeCount(t, s, `SELECT count(*) FROM activity_log WHERE ts_ms IS NULL`) != 1 {
		t.Error("the undated activity_log row was pruned")
	}
	return out
}

func newPruneStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "facts")
	mustOpen(t, dir).Close()
	return dir
}

func TestLogPrune_Retention(t *testing.T) {
	day := 24 * time.Hour
	for _, c := range []struct {
		setting string
		want    [4]int // rows left of 10, 100, 300 and 400 days old
	}{
		{"", [4]int{3, 3, 3, 3}}, // unset: 365 days
		{"365d", [4]int{3, 3, 3, 3}},
		{"90d", [4]int{1, 1, 1, 1}},
		{"forever", [4]int{4, 4, 4, 4}},
		{"bogus", [4]int{3, 3, 3, 3}}, // invalid keeps the default
	} {
		t.Run("setting="+c.setting, func(t *testing.T) {
			t.Setenv(usage.RetentionEnv, c.setting)
			// The store is created before the clock moves, so the rows
			// below are older than any prune it has recorded.
			dir := newPruneStore(t)
			seedLogRows(t, dir, 10*day, 100*day, 300*day, 400*day)
			prunePace(t, pruneBase.Add(48*time.Hour), 50_000, 0, time.Minute)
			if got := logRowCounts(t, dir); got != c.want {
				t.Errorf("rows left = %v, want %v", got, c.want)
			}
		})
	}
}

// A prune runs at most once per interval: rows that age past the
// retention within a day of the last prune wait for the next.
func TestLogPrune_AtMostDaily(t *testing.T) {
	t.Setenv(usage.RetentionEnv, "30d")
	clk := prunePace(t, pruneBase, 50_000, 0, time.Minute)
	dir := newPruneStore(t) // prunes at pruneBase, finding nothing
	seedLogRows(t, dir, 40*24*time.Hour)

	*clk = pruneBase.Add(time.Hour)
	if got := logRowCounts(t, dir); got != [4]int{1, 1, 1, 1} {
		t.Errorf("an hour after the last prune: rows %v, want all kept", got)
	}
	*clk = pruneBase.Add(25 * time.Hour)
	if got := logRowCounts(t, dir); got != [4]int{0, 0, 0, 0} {
		t.Errorf("a day after the last prune: rows %v, want all pruned", got)
	}
	s := mustOpen(t, dir)
	defer s.Close()
	if last, ok := usage.LastPrune(s.db); !ok || !last.Equal(pruneBase.Add(25*time.Hour)) {
		t.Errorf("last prune = %v, %v", last, ok)
	}
}

// A prune is paced like the backfills: with a budget of one batch per
// open, each open deletes one batch, and the prune's time is recorded only
// when it finishes.
func TestLogPrune_PacedAcrossOpens(t *testing.T) {
	t.Setenv(usage.RetentionEnv, "30d")
	dir := newPruneStore(t)
	day := 24 * time.Hour
	seedLogRows(t, dir, 40*day, 41*day, 42*day, 1*day)
	prunePace(t, pruneBase.Add(48*time.Hour), 2, 0, 0)

	// activity_log first: 3 old rows, 2 per open.
	if got := logRowCounts(t, dir); got != [4]int{2, 4, 4, 4} {
		t.Errorf("after one open: %v", got)
	}
	s := mustOpen(t, dir) // second batch of activity_log
	if _, ok := usage.LastPrune(s.db); !ok {
		t.Fatal("the store's first open recorded no prune")
	}
	if last, _ := usage.LastPrune(s.db); last.Equal(pruneBase.Add(48 * time.Hour)) {
		t.Error("an unfinished prune recorded its time")
	}
	s.Close()
	for range 8 {
		mustOpen(t, dir).Close()
	}
	if got := logRowCounts(t, dir); got != [4]int{1, 1, 1, 1} {
		t.Errorf("after later opens: %v, want only the recent rows", got)
	}
	s = mustOpen(t, dir)
	defer s.Close()
	if last, _ := usage.LastPrune(s.db); !last.Equal(pruneBase.Add(48 * time.Hour)) {
		t.Errorf("finished prune recorded %v", last)
	}
}

func TestParseRetention(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": usage.DefaultLogRetention, "365d": 365 * 24 * time.Hour, "90D": 90 * 24 * time.Hour,
		"12w": 84 * 24 * time.Hour, "48h": 48 * time.Hour,
	} {
		if got, forever, err := usage.ParseRetention(in); err != nil || forever || got != want {
			t.Errorf("ParseRetention(%q) = %v, %v, %v", in, got, forever, err)
		}
	}
	if _, forever, err := usage.ParseRetention("forever"); !forever || err != nil {
		t.Error("forever")
	}
	// Spans past what a time.Duration holds would wrap negative and put
	// the prune's cutoff in the future; they keep forever instead.
	for _, huge := range []string{"999999d", "99999w", "9999999h"} {
		if got, forever, err := usage.ParseRetention(huge); !forever || err != nil || got != 0 {
			t.Errorf("ParseRetention(%q) = %v, %v, %v; want forever", huge, got, forever, err)
		}
	}
	for _, bad := range []string{"0d", "-3d", "d", "10", "1y", "ten days"} {
		if got, forever, err := usage.ParseRetention(bad); err == nil || forever || got != usage.DefaultLogRetention {
			t.Errorf("ParseRetention(%q) = %v, %v, %v; want the default and an error", bad, got, forever, err)
		}
	}
}
