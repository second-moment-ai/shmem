package store

import (
	"testing"
	"time"
)

// insertActivityAt writes an activity_log row backdated to `age` ago.
// LogActivity always stamps CURRENT_TIMESTAMP, so spanning a week
// boundary requires writing the timestamp directly.
func insertActivityAt(t *testing.T, s *FactStore, eventType, caller string, age time.Duration) {
	t.Helper()
	ts := time.Now().UTC().Add(-age).Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(
		`INSERT INTO activity_log (event_type, status, caller_user, caller_agent, timestamp)
		 VALUES (?, '', ?, 'test', ?)`,
		eventType, caller, ts,
	); err != nil {
		t.Fatalf("insert activity: %v", err)
	}
}

// TestActivitySinceSpansWeekBoundary is the regression this method exists
// for. WAW groups by calendar week, so a rolling 7-day window straddles
// two buckets and no single bucket holds the answer — the heartbeat used
// to read waw[0], the *older partial* bucket, and under-reported reads
// for anyone whose activity fell in the newer one.
func TestActivitySinceSpansWeekBoundary(t *testing.T) {
	s := newTestStore(t)

	// Spread events across the last six days so they land in whichever
	// calendar weeks that window covers, regardless of what day the test
	// runs. Every one of these is inside a trailing 7-day window.
	for _, age := range []time.Duration{
		12 * time.Hour,
		36 * time.Hour,
		60 * time.Hour,
		84 * time.Hour,
		108 * time.Hour,
		132 * time.Hour,
	} {
		insertActivityAt(t, s, "recall", "alice", age)
	}

	got, err := s.ActivitySince(7)
	if err != nil {
		t.Fatalf("ActivitySince: %v", err)
	}
	if got.Recalls != 6 {
		t.Errorf("Recalls = %d, want 6 (events spread across a week boundary)", got.Recalls)
	}

	// The old waw[0] read would have seen only the subset in the older
	// bucket. Assert we beat that: a single bucket cannot hold all six
	// unless the window happens not to straddle, so compare directly.
	waw, err := s.WAW(1)
	if err != nil {
		t.Fatalf("WAW: %v", err)
	}
	if len(waw) > 1 && waw[0].Recalls == got.Recalls {
		t.Errorf("waw[0].Recalls = %d equals the window total across %d buckets; "+
			"expected the bucket to be a strict subset", waw[0].Recalls, len(waw))
	}
}

func TestActivitySinceCountsByType(t *testing.T) {
	s := newTestStore(t)

	insertActivityAt(t, s, "recall", "alice", time.Hour)
	insertActivityAt(t, s, "recall", "alice", 2*time.Hour)
	insertActivityAt(t, s, "ask", "alice", 3*time.Hour)
	insertActivityAt(t, s, "insert", "bob", 4*time.Hour)

	got, err := s.ActivitySince(7)
	if err != nil {
		t.Fatalf("ActivitySince: %v", err)
	}
	if got.Recalls != 2 {
		t.Errorf("Recalls = %d, want 2", got.Recalls)
	}
	if got.AskMemory != 1 {
		t.Errorf("AskMemory = %d, want 1", got.AskMemory)
	}
	if got.Inserts != 1 {
		t.Errorf("Inserts = %d, want 1", got.Inserts)
	}
	// alice and bob, counted once each — not once per week bucket, which
	// is why this can't be a sum over WAW rows.
	if got.UniqueUsers != 2 {
		t.Errorf("UniqueUsers = %d, want 2", got.UniqueUsers)
	}
	if got.Days != 7 {
		t.Errorf("Days = %d, want 7", got.Days)
	}
}

func TestActivitySinceExcludesOlderEvents(t *testing.T) {
	s := newTestStore(t)

	insertActivityAt(t, s, "recall", "alice", 2*time.Hour)
	insertActivityAt(t, s, "recall", "alice", 30*24*time.Hour)

	got, err := s.ActivitySince(7)
	if err != nil {
		t.Fatalf("ActivitySince: %v", err)
	}
	if got.Recalls != 1 {
		t.Errorf("Recalls = %d, want 1 (the 30-day-old event is outside the window)", got.Recalls)
	}
}

func TestActivitySinceEmptyStore(t *testing.T) {
	s := newTestStore(t)

	// SUM over zero rows is NULL in SQLite; without COALESCE the scan
	// fails rather than returning zeroes.
	got, err := s.ActivitySince(7)
	if err != nil {
		t.Fatalf("ActivitySince on empty store: %v", err)
	}
	if got.Recalls != 0 || got.Inserts != 0 || got.AskMemory != 0 || got.UniqueUsers != 0 {
		t.Errorf("empty store returned %+v, want all zeroes", got)
	}
}
