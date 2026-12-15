package pending

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Helpers

func newTestQueue(t *testing.T) *Queue {
	t.Helper()
	q, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func factWithKey(key string) types.Fact {
	return types.Fact{
		ID:        types.NewFactID(),
		Content:   "fact " + key,
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		DedupKey:  key,
	}
}

// Append + Drain happy path: enqueue 3 facts, drain successfully, queue
// is empty, send was called once per fact in FIFO order.
func TestAppendDrain_HappyPath(t *testing.T) {
	q := newTestQueue(t)

	for _, key := range []string{"k1", "k2", "k3"} {
		if _, err := q.Append(factWithKey(key)); err != nil {
			t.Fatalf("Append %s: %v", key, err)
		}
	}

	var sent []string
	res, err := q.Drain(context.Background(), func(_ context.Context, f types.Fact) error {
		sent = append(sent, f.DedupKey)
		return nil
	})
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if res.Sent != 3 || res.Failed != 0 {
		t.Errorf("DrainResult = %+v, want {Sent:3 Failed:0}", res)
	}
	if got, want := sent, []string{"k1", "k2", "k3"}; !equalStr(got, want) {
		t.Errorf("send order = %v, want %v", got, want)
	}

	stats, _ := q.Stats()
	if stats.Pending != 0 {
		t.Errorf("expected empty queue after successful drain, got Pending=%d", stats.Pending)
	}
}

// Empty DedupKey is rejected — replay can't work without it.
func TestAppend_RejectsEmptyDedupKey(t *testing.T) {
	q := newTestQueue(t)
	f := factWithKey("")
	_, err := q.Append(f)
	if err == nil {
		t.Fatal("expected error when DedupKey is empty")
	}
}

// Re-Append with same DedupKey is a no-op — the row already exists.
// This is important: a retry path that re-enqueues on each hook
// failure shouldn't create duplicate queue entries for the same fact.
func TestAppend_DuplicateKeyIsNoOp(t *testing.T) {
	q := newTestQueue(t)
	f := factWithKey("same")
	id1, err := q.Append(f)
	if err != nil {
		t.Fatalf("first Append: %v", err)
	}
	id2, err := q.Append(f)
	if err != nil {
		t.Fatalf("second Append: %v", err)
	}
	if id1 == 0 {
		t.Error("first Append should have returned a non-zero id")
	}
	if id2 != 0 {
		t.Errorf("second Append should return 0 (no-op), got %d", id2)
	}

	stats, _ := q.Stats()
	if stats.Pending != 1 {
		t.Errorf("Pending = %d, want 1 after duplicate Append", stats.Pending)
	}
}

// On send failure: entry stays, retry_count bumps, last_error captured.
// Next Drain attempt sees the entry again. This is the offline-replay
// loop: hook fires, send fails, queue keeps the fact for later.
func TestDrain_FailureKeepsEntryAndIncrementsRetry(t *testing.T) {
	q := newTestQueue(t)
	_, _ = q.Append(factWithKey("k1"))

	sendErr := errors.New("server unreachable")
	res, err := q.Drain(context.Background(), func(_ context.Context, _ types.Fact) error {
		return sendErr
	})
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if res.Sent != 0 || res.Failed != 1 {
		t.Errorf("DrainResult = %+v, want {Sent:0 Failed:1}", res)
	}

	stats, _ := q.Stats()
	if stats.Pending != 1 {
		t.Errorf("Pending = %d, want 1 (entry should still be queued)", stats.Pending)
	}
	if stats.Retried != 1 {
		t.Errorf("Retried = %d, want 1", stats.Retried)
	}
	if stats.LastError != "server unreachable" {
		t.Errorf("LastError = %q, want %q", stats.LastError, sendErr.Error())
	}

	// Second drain attempt: still there, can succeed this time
	// (simulating network recovery).
	res2, err := q.Drain(context.Background(), func(_ context.Context, _ types.Fact) error { return nil })
	if err != nil {
		t.Fatalf("Drain #2: %v", err)
	}
	if res2.Sent != 1 {
		t.Errorf("Drain #2 should send the retry, got %+v", res2)
	}
	stats2, _ := q.Stats()
	if stats2.Pending != 0 {
		t.Errorf("queue should be empty after successful retry, got %+v", stats2)
	}
}

// Context cancellation during Drain stops processing partway through
// and reports the unprocessed entries in Skipped. The partial work
// stays in the queue for the next pass.
func TestDrain_ContextCancellation(t *testing.T) {
	q := newTestQueue(t)
	for i := 0; i < 5; i++ {
		_, _ = q.Append(factWithKey("k" + string(rune('1'+i))))
	}

	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32

	res, err := q.Drain(ctx, func(_ context.Context, _ types.Fact) error {
		n := calls.Add(1)
		if n == 2 {
			cancel() // cancel after 2nd send completes
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	if res.Sent != 2 {
		t.Errorf("Sent = %d, want 2", res.Sent)
	}
	if res.Skipped < 1 {
		t.Errorf("Skipped = %d, expected at least 1", res.Skipped)
	}

	// Remaining entries still in queue.
	stats, _ := q.Stats()
	if stats.Pending == 0 {
		t.Errorf("expected unprocessed entries to remain, got empty queue")
	}
}

// Re-opening the queue picks up the persisted state — important
// because every hook invocation is a fresh subprocess that opens
// the queue file from scratch.
func TestQueue_PersistsAcrossOpens(t *testing.T) {
	dir := t.TempDir()
	q1, err := Open(dir)
	if err != nil {
		t.Fatalf("Open #1: %v", err)
	}
	_, _ = q1.Append(factWithKey("persistent"))
	if err := q1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	q2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open #2: %v", err)
	}
	defer q2.Close()
	stats, _ := q2.Stats()
	if stats.Pending != 1 {
		t.Errorf("re-opened queue: Pending = %d, want 1", stats.Pending)
	}
}

func TestClear_RemovesAll(t *testing.T) {
	q := newTestQueue(t)
	for _, k := range []string{"a", "b", "c"} {
		_, _ = q.Append(factWithKey(k))
	}
	n, err := q.Clear()
	if err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if n != 3 {
		t.Errorf("Clear returned %d, want 3", n)
	}
	stats, _ := q.Stats()
	if stats.Pending != 0 {
		t.Errorf("Pending after Clear = %d", stats.Pending)
	}
}

func TestAppend_OnClosedQueueErrors(t *testing.T) {
	q := newTestQueue(t)
	_ = q.Close()
	_, err := q.Append(factWithKey("x"))
	if err == nil {
		t.Error("expected error on closed queue")
	}
}

// --- helpers ---

func equalStr(a, b []string) bool {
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

// Append refuses facts over types.MaxFactSize — the server rejects them
// on every delivery attempt, so queuing one creates a poison row.
func TestAppend_RejectsOversizedFact(t *testing.T) {
	q := newTestQueue(t)

	f := factWithKey("big")
	f.Content = strings.Repeat("x", types.MaxFactSize+1)
	if _, err := q.Append(f); !errors.Is(err, types.ErrFactTooLarge) {
		t.Fatalf("Append oversized: err = %v, want types.ErrFactTooLarge", err)
	}

	stats, err := q.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Pending != 0 {
		t.Errorf("queue holds %d rows after rejected Append, want 0", stats.Pending)
	}
}

// Rows queued by builds that predate the Append size check may exceed
// the cap. Drain deletes them (counted as Dropped) without calling send,
// instead of retrying them forever.
func TestDrain_DropsOversizedRows(t *testing.T) {
	q := newTestQueue(t)

	if _, err := q.Append(factWithKey("ok")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// Insert an oversized row directly — simulates a legacy queue file.
	big := strings.Repeat("x", types.MaxFactSize+1)
	if _, err := q.db.Exec(
		`INSERT INTO push_queue (dedup_key, content, source, timestamp) VALUES (?, ?, ?, ?)`,
		"big", big, "tool", time.Now().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert oversized row: %v", err)
	}

	var sent []string
	res, err := q.Drain(context.Background(), func(_ context.Context, f types.Fact) error {
		sent = append(sent, f.DedupKey)
		return nil
	})
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if res.Sent != 1 || res.Dropped != 1 || res.Failed != 0 {
		t.Errorf("DrainResult = %+v, want {Sent:1 Dropped:1 Failed:0}", res)
	}
	if len(sent) != 1 || sent[0] != "ok" {
		t.Errorf("send saw %v, want just [ok] (oversized row must not be sent)", sent)
	}

	stats, err := q.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Pending != 0 {
		t.Errorf("queue holds %d rows after drain, want 0 (oversized row not deleted)", stats.Pending)
	}
}
