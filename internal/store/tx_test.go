package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func txFact(content, project string) types.Fact {
	return types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser, Timestamp: time.Now(), Project: project}
}

// What a unit writes is there afterwards, all of it.
func TestUpdateCommitsTogether(t *testing.T) {
	s := newTestStore(t)
	f := txFact("the launch is on friday", "team")
	err := s.Update(context.Background(), func(tx *Tx) error {
		if err := tx.Insert(f); err != nil {
			return err
		}
		added, err := tx.AddMembership(f.ID, "plans", "alice", time.Time{})
		if err == nil && !added {
			t.Error("AddMembership to a new project reported nothing added")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(f.ID); got == nil {
		t.Fatal("the fact is missing after the unit committed")
	}
	if ms, _ := s.MembershipsOf(f.ID); len(ms) != 2 {
		t.Errorf("memberships = %+v, want team and plans", ms)
	}
}

// A unit that ends in an error leaves nothing behind: not the fact, and
// not the membership written before the error.
func TestUpdateRollsBackOnError(t *testing.T) {
	s := newTestStore(t)
	kept := txFact("kept", "team")
	if err := s.Add(kept); err != nil {
		t.Fatal(err)
	}
	f := txFact("never stored", "team")
	boom := errors.New("boom")
	err := s.Update(context.Background(), func(tx *Tx) error {
		if err := tx.Insert(f); err != nil {
			return err
		}
		if _, err := tx.RemoveMembership(kept.ID, "team"); err != nil {
			return err
		}
		if _, err := tx.Delete(kept.ID); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Update = %v, want the function's error", err)
	}
	if got, _ := s.Get(f.ID); got != nil {
		t.Error("the fact inserted before the error is stored")
	}
	if ms, _ := s.MembershipsOf(f.ID); len(ms) != 0 {
		t.Errorf("its membership is stored: %+v", ms)
	}
	if got, _ := s.Get(kept.ID); got == nil {
		t.Error("the fact deleted before the error is gone")
	}
	if ms, _ := s.MembershipsOf(kept.ID); len(ms) != 1 {
		t.Errorf("the membership removed before the error = %+v, want it back", ms)
	}
}

// A failed call ends the unit even when the function carries on and
// returns nil: nothing it wrote is kept.
func TestUpdateRollsBackWhenACallFailed(t *testing.T) {
	s := newTestStore(t)
	held := txFact("already here", "")
	if err := s.Add(held); err != nil {
		t.Fatal(err)
	}
	first := txFact("written before the failure", "")
	err := s.Update(context.Background(), func(tx *Tx) error {
		if err := tx.Insert(first); err != nil {
			return err
		}
		dup := txFact("same id", "")
		dup.ID = held.ID
		if err := tx.Insert(dup); !errors.Is(err, ErrExists) {
			t.Errorf("Insert under a held id = %v, want ErrExists", err)
		}
		if _, err := tx.Len(); !errors.Is(err, ErrExists) {
			t.Errorf("a call after the failure = %v, want the failure", err)
		}
		return nil
	})
	if !errors.Is(err, ErrExists) {
		t.Fatalf("Update = %v, want the failed call's error", err)
	}
	if got, _ := s.Get(first.ID); got != nil {
		t.Error("a write from the failed unit is stored")
	}
}

// A held dedup key is refused the same way.
func TestInsertRefusesAHeldDedupKey(t *testing.T) {
	s := newTestStore(t)
	held := txFact("first", "")
	held.DedupKey = "k"
	if err := s.Add(held); err != nil {
		t.Fatal(err)
	}
	err := s.Update(context.Background(), func(tx *Tx) error {
		dup := txFact("second", "")
		dup.DedupKey = "k"
		return tx.Insert(dup)
	})
	if !errors.Is(err, ErrExists) {
		t.Fatalf("Update = %v, want ErrExists", err)
	}
}

// A panic rolls the unit back and leaves the store usable.
func TestUpdateRollsBackOnPanic(t *testing.T) {
	s := newTestStore(t)
	f := txFact("never stored", "team")
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not reach the caller")
			}
		}()
		_ = s.Update(context.Background(), func(tx *Tx) error {
			if err := tx.Insert(f); err != nil {
				t.Fatal(err)
			}
			panic("boom")
		})
	}()
	if got, _ := s.Get(f.ID); got != nil {
		t.Error("the fact inserted before the panic is stored")
	}
	after := txFact("stored afterwards", "")
	if err := s.Update(context.Background(), func(tx *Tx) error { return tx.Insert(after) }); err != nil {
		t.Fatalf("a unit after the panic: %v", err)
	}
}

// A unit reads what it wrote.
func TestUpdateReadsItsOwnWrites(t *testing.T) {
	s := newTestStore(t)
	f := txFact("mine", "team")
	f.DedupKey = "k"
	err := s.Update(context.Background(), func(tx *Tx) error {
		if err := tx.Insert(f); err != nil {
			return err
		}
		if got, err := tx.Get(f.ID); err != nil || got == nil {
			t.Errorf("Get = %v, %v; want the fact just inserted", got, err)
		}
		if got, err := tx.FindByDedupKey("k"); err != nil || got == nil {
			t.Errorf("FindByDedupKey = %v, %v; want the fact just inserted", got, err)
		}
		if n, err := tx.Len(); err != nil || n != 1 {
			t.Errorf("Len = %d, %v; want 1", n, err)
		}
		if in, err := tx.FactIDsInProjects([]string{"team"}); err != nil || !in[f.ID] {
			t.Errorf("FactIDsInProjects = %v, %v; want the fact", in, err)
		}
		removed, err := tx.RemoveMembership(f.ID, "team")
		if err != nil || !removed {
			t.Errorf("RemoveMembership = %v, %v; want it removed", removed, err)
		}
		if ms, err := tx.MembershipsOf(f.ID); err != nil || len(ms) != 0 {
			t.Errorf("MembershipsOf after the removal = %+v, %v; want none", ms, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Units run one at a time, so looking for a fact and then storing it is
// safe: of many writers with one dedup key, one stores and the rest
// find it. Two handles on one file stand in for two processes.
func TestUpdateSerializesCheckThenInsert(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	var stores []*FactStore
	for range 2 {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}
	const writers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	stored := 0
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := stores[i%2].Update(context.Background(), func(tx *Tx) error {
				held, err := tx.FindByDedupKey("k")
				if err != nil || held != nil {
					return err
				}
				f := txFact("one of many", "")
				f.DedupKey = "k"
				if err := tx.Insert(f); err != nil {
					return err
				}
				mu.Lock()
				stored++
				mu.Unlock()
				return nil
			})
			if err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if stored != 1 {
		t.Errorf("%d writers stored the fact, want 1", stored)
	}
	if n, _ := stores[0].Len(); n != 1 {
		t.Errorf("the store holds %d facts, want 1", n)
	}
}

// A View reads one moment: a fact another handle stores while it runs
// is not in it.
func TestViewReadsOneSnapshot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	other, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := s.Add(txFact("first", "")); err != nil {
		t.Fatal(err)
	}
	late := txFact("stored during the view", "")
	err = s.View(context.Background(), func(tx *ReadTx) error {
		before, err := tx.Len()
		if err != nil {
			return err
		}
		if err := other.Add(late); err != nil {
			return err
		}
		after, err := tx.Len()
		if err != nil {
			return err
		}
		if before != 1 || after != 1 {
			t.Errorf("Len before and after the other write = %d, %d; want 1, 1", before, after)
		}
		if got, err := tx.Get(late.ID); err != nil || got != nil {
			t.Errorf("Get of the later fact = %v, %v; want nothing", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := s.Len(); n != 2 {
		t.Errorf("Len after the view = %d, want 2", n)
	}
}

// A Tx kept past its unit refuses every call.
func TestTxRefusesCallsAfterItsUnit(t *testing.T) {
	s := newTestStore(t)
	var kept *Tx
	if err := s.Update(context.Background(), func(tx *Tx) error { kept = tx; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := kept.Insert(txFact("late", "")); !errors.Is(err, errTxDone) {
		t.Errorf("Insert after the unit = %v, want it refused", err)
	}
	if _, err := kept.Get("x"); !errors.Is(err, errTxDone) {
		t.Errorf("Get after the unit = %v, want it refused", err)
	}
}

// Removing the last membership of a fact whose metadata is empty or not
// JSON commits: the orphan check reads such a fact as locally authored
// and leaves it, and does not fail the unit.
func TestUpdateRemovesLastMembershipOfUnreadableMetadata(t *testing.T) {
	for _, meta := range []string{"", "{not json"} {
		s := newTestStore(t)
		f := txFact("metadata "+meta, "team")
		if err := s.Add(f); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE facts SET metadata = ? WHERE id = ?`, meta, string(f.ID)); err != nil {
			t.Fatal(err)
		}
		err := s.Update(context.Background(), func(tx *Tx) error {
			if _, err := tx.RemoveMembership(f.ID, "team"); err != nil {
				return err
			}
			deleted, err := tx.DeleteIfOrphanReplica(f.ID)
			if deleted {
				t.Errorf("metadata %q: a fact with no via was deleted", meta)
			}
			return err
		})
		if err != nil {
			t.Fatalf("metadata %q: %v", meta, err)
		}
		if ms, _ := s.MembershipsOf(f.ID); len(ms) != 0 {
			t.Errorf("metadata %q: memberships = %+v, want none", meta, ms)
		}
		if got, _ := s.Get(f.ID); got == nil {
			t.Errorf("metadata %q: the fact is gone", meta)
		}
	}
}
