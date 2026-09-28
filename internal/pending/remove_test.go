package pending

import (
	"context"
	gosync "sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// queuedFact is a fact as the sync layer queues it: its id rides the
// metadata.
func queuedFact(key string) types.Fact {
	f := factWithKey(key)
	f.Metadata = map[string]string{"id": string(f.ID)}
	return f
}

func drainKeys(t *testing.T, q *Queue) []string {
	t.Helper()
	var sent []string
	if _, err := q.Drain(context.Background(), func(_ context.Context, f types.Fact) error {
		sent = append(sent, f.DedupKey)
		return nil
	}); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return sent
}

// Remove matches rows by fact id or by dedup key (legacy rows carry no
// id), removes every row of a fact queued twice, and leaves the rest.
func TestRemove_ByIDAndDedupKey(t *testing.T) {
	q := newTestQueue(t)
	twice := queuedFact("twice-1")
	again := twice
	again.DedupKey = "twice-2"
	legacy := factWithKey("legacy") // no id in metadata
	keep := queuedFact("keep")
	for _, f := range []types.Fact{twice, again, legacy, keep} {
		if _, err := q.Append(f); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := q.Remove([]types.FactID{twice.ID}, []string{"legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 3 {
		t.Fatalf("removed %d rows, want 3 (both copies of one fact + the legacy row)", len(removed))
	}
	if got := drainKeys(t, q); !equalStr(got, []string{"keep"}) {
		t.Errorf("drain sent %v, want only [keep]", got)
	}
}

// A row removed after the drain's snapshot is never sent.
func TestDrain_SkipsRowRemovedAfterSnapshot(t *testing.T) {
	q := newTestQueue(t)
	first, second := queuedFact("first"), queuedFact("second")
	for _, f := range []types.Fact{first, second} {
		if _, err := q.Append(f); err != nil {
			t.Fatal(err)
		}
	}
	var sent []string
	res, err := q.Drain(context.Background(), func(_ context.Context, f types.Fact) error {
		sent = append(sent, f.DedupKey)
		if f.DedupKey == "first" {
			if _, err := q.Remove([]types.FactID{second.ID}, nil); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !equalStr(sent, []string{"first"}) || res.Sent != 1 || res.Withdrawn != 1 {
		t.Errorf("sent %v, result %+v; want only first sent and one withdrawn", sent, res)
	}
}

// A row removed while its own send is in flight is retracted: the
// remote got a copy of a fact deleted meanwhile.
func TestDrain_RetractsRowRemovedMidSend(t *testing.T) {
	q := newTestQueue(t)
	f := queuedFact("racy")
	if _, err := q.Append(f); err != nil {
		t.Fatal(err)
	}
	var retracted []string
	res, err := q.Drain(context.Background(), func(_ context.Context, got types.Fact) error {
		if _, err := q.Remove([]types.FactID{f.ID}, nil); err != nil {
			t.Error(err)
		}
		return nil
	}, DrainOptions{Retract: func(_ context.Context, got types.Fact) error {
		retracted = append(retracted, got.Metadata["id"])
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !equalStr(retracted, []string{string(f.ID)}) || res.Sent != 0 || res.Withdrawn != 1 {
		t.Errorf("retracted %v, result %+v; want the fact retracted and counted withdrawn", retracted, res)
	}
}

// Two drainers on the same queue file (the MCP ticker and a write's
// post-insert push, or two `shmem push` runs) never retract a live
// fact: only one drains at a time, and the other skips.
func TestDrain_ConcurrentDrainersDoNotRetract(t *testing.T) {
	dir := t.TempDir()
	open := func() *Queue {
		q, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = q.Close() })
		return q
	}
	q1, q2 := open(), open()
	if _, err := q1.Append(queuedFact("live")); err != nil {
		t.Fatal(err)
	}

	var mu gosync.Mutex
	sent, retracted := 0, 0
	opts := DrainOptions{Retract: func(context.Context, types.Fact) error {
		mu.Lock()
		retracted++
		mu.Unlock()
		return nil
	}}
	send := func(context.Context, types.Fact) error {
		time.Sleep(20 * time.Millisecond) // hold the send open so the drains overlap
		mu.Lock()
		sent++
		mu.Unlock()
		return nil
	}
	var wg gosync.WaitGroup
	results := make([]DrainResult, 2)
	for i, q := range []*Queue{q1, q2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := q.Drain(context.Background(), send, opts)
			if err != nil {
				t.Error(err)
			}
			results[i] = res
		}()
	}
	wg.Wait()
	if retracted != 0 || sent < 1 {
		t.Errorf("sent %d, retracted %d (results %+v); want the fact sent and never retracted", sent, retracted, results)
	}
	if s, _ := q1.Stats(); s.Pending != 0 {
		t.Errorf("queue still holds %d row(s)", s.Pending)
	}
}

// Restore re-queues only the removed rows of the facts named.
func TestRestore_RequeuesNamedFacts(t *testing.T) {
	q := newTestQueue(t)
	a, b := queuedFact("a"), queuedFact("b")
	for _, f := range []types.Fact{a, b} {
		if _, err := q.Append(f); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := q.Remove([]types.FactID{a.ID, b.ID}, nil)
	if err != nil || len(removed) != 2 {
		t.Fatalf("Remove = %d, %v", len(removed), err)
	}
	if err := q.Restore(removed, []types.FactID{b.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if got := drainKeys(t, q); !equalStr(got, []string{"b"}) {
		t.Errorf("drain sent %v, want only [b]", got)
	}
}
