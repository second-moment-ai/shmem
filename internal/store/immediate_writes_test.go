package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// The tests here follow TestAddBatch_WaitsForAnotherWriter: a write that
// starts while another connection holds the write lock must wait for it,
// not fail at once with "database is locked". The writer opens its store
// fresh, as a CLI command does, after the store was set up and closed.

const lockHold = 300 * time.Millisecond

// writeDuringLock opens dir twice, takes the write lock through one handle
// for lockHold, and meanwhile runs write on the other. It fails the test
// unless write succeeds after waiting for the lock.
func writeDuringLock(t *testing.T, dir, what string, write func(*FactStore) error) {
	t.Helper()
	writer, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	holder, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	held, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- withImmediateTx(holder.db, func(*sql.Conn) error {
			close(held)
			time.Sleep(lockHold)
			return nil
		})
	}()
	<-held

	start := time.Now()
	if err := write(writer); err != nil {
		t.Fatalf("%s while another connection held the write lock: %v", what, err)
	}
	if waited := time.Since(start); waited < lockHold/2 {
		t.Errorf("%s returned after %v; want it to have waited for the lock", what, waited)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// storeWithFact returns a store directory holding one fact, "a".
func storeWithFact(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addFactAt(t, s, "a", "note a", time.Now())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Creating a model's vec table reads vec_models before it writes.
func TestPrepareVectors_WaitsForAnotherWriter(t *testing.T) {
	dir := storeWithFact(t)
	writeDuringLock(t, dir, "PrepareVectors", func(s *FactStore) error {
		return s.PrepareVectors("m", 3)
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if dim, err := s.VectorDim("m"); err != nil || dim != 3 {
		t.Errorf("VectorDim = %d, %v; want 3", dim, err)
	}
}

// The first save for a model creates its vec table, as PrepareVectors does.
func TestSaveVectors_FirstSaveWaitsForAnotherWriter(t *testing.T) {
	dir := storeWithFact(t)
	writeDuringLock(t, dir, "SaveVectors", func(s *FactStore) error {
		return s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0, 0}})
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.CountVectors("m"); err != nil || n != 1 {
		t.Errorf("CountVectors = %d, %v; want 1", n, err)
	}
}
