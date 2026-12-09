package store

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// AddBatch waits for another connection's write lock instead of failing
// with "database is locked". The writer here opens its store fresh, as a
// CLI command does, so its batch is the first insert on its connection;
// a deferred transaction there failed at once while the lock was held.
func TestAddBatch_WaitsForAnotherWriter(t *testing.T) {
	dir := t.TempDir()
	holder, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	writer, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	const hold = 300 * time.Millisecond
	held, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- withImmediateTx(holder.db, func(*sql.Conn) error {
			close(held)
			time.Sleep(hold)
			return nil
		})
	}()
	<-held

	var facts []types.Fact
	for i := range 50 {
		facts = append(facts, types.Fact{
			ID:        types.FactID(fmt.Sprintf("batch-%d", i)),
			Content:   fmt.Sprintf("fact %d about the import", i),
			Source:    types.SourceUser,
			Timestamp: time.Now(),
		})
	}
	start := time.Now()
	if err := writer.AddBatch(facts); err != nil {
		t.Fatalf("AddBatch while another connection held the write lock: %v", err)
	}
	if waited := time.Since(start); waited < hold/2 {
		t.Errorf("AddBatch returned after %v; want it to have waited for the lock", waited)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	n, err := writer.Len()
	if err != nil {
		t.Fatal(err)
	}
	if n != len(facts) {
		t.Errorf("stored %d facts, want %d", n, len(facts))
	}
}
