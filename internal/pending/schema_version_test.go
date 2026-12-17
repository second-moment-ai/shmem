package pending

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func readUserVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestOpenStampsSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	q.Close()

	if got := readUserVersion(t, filepath.Join(dir, "queue.db")); got != CurrentSchemaVersion {
		t.Errorf("fresh queue user_version = %d, want %d", got, CurrentSchemaVersion)
	}
}

// A queue written by a newer shmem must be refused, not opened. This queue
// holds local writes that have not yet reached the remote, so an older binary
// reading a shape it does not understand drops pushes rather than merely
// costing a re-sync.
func TestOpenRefusesNewerSchema(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	q.Close()

	path := filepath.Join(dir, "queue.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	db.Close()

	if _, err := Open(dir); err == nil {
		t.Fatal("expected Open to refuse a queue stamped by a newer shmem")
	} else if !strings.Contains(err.Error(), "newer version of shmem") {
		t.Errorf("error should name the cause, got: %v", err)
	}
}

// Reopening at the same version must not fail, and must not churn the stamp.
func TestOpenIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		q, err := Open(dir)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		q.Close()
	}
	if got := readUserVersion(t, filepath.Join(dir, "queue.db")); got != CurrentSchemaVersion {
		t.Errorf("user_version = %d after three opens, want %d", got, CurrentSchemaVersion)
	}
}
