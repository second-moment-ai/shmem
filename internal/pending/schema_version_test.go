package pending

import (
	"database/sql"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/storeloc"
	"os"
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

	if got := readUserVersion(t, filepath.Join(dir, "local.db")); got != CurrentSchemaVersion {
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

	path := filepath.Join(dir, "local.db")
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
	if got := readUserVersion(t, filepath.Join(dir, "local.db")); got != CurrentSchemaVersion {
		t.Errorf("user_version = %d after three opens, want %d", got, CurrentSchemaVersion)
	}
}

// Writes an older release left in pending/queue.db come into local.db on
// the first OpenAt, oldest first, and the file is set aside.
func TestOpenAtImportsLegacyQueue(t *testing.T) {
	root := t.TempDir()
	legacyDir := filepath.Join(root, "pending")
	if err := os.MkdirAll(legacyDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(legacyDir, "queue.db")
	db, err := sql.Open("sqlite", legacy)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE queue (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			dedup_key   TEXT NOT NULL UNIQUE,
			content     TEXT NOT NULL,
			source      TEXT NOT NULL,
			timestamp   TEXT NOT NULL,
			metadata    TEXT NOT NULL DEFAULT '',
			project     TEXT NOT NULL DEFAULT '',
			retry_count INTEGER NOT NULL DEFAULT 0,
			last_error  TEXT NOT NULL DEFAULT '',
			queued_at   TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		`INSERT INTO queue (dedup_key, content, source, timestamp, retry_count) VALUES ('k1', 'first', 'user', '2026-01-02T03:04:05Z', 2)`,
		`INSERT INTO queue (dedup_key, content, source, timestamp) VALUES ('k2', 'second', 'user', '2026-01-02T03:04:06Z')`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	loc := storeloc.Location{Root: root}
	for i := 0; i < 2; i++ {
		q, err := OpenAt(loc)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		rows, err := q.db.Query(`SELECT dedup_key, retry_count FROM push_queue ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%s:%d", k, n))
		}
		rows.Close()
		q.Close()
		if strings.Join(got, ",") != "k1:2,k2:0" {
			t.Fatalf("open %d: queue = %v, want k1:2 then k2:0", i, got)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "legacy", "pending", "queue.db")); err != nil {
		t.Errorf("the imported queue.db should be kept in legacy/: %v", err)
	}
	if got := readUserVersion(t, legacy); got <= legacySchemaVersion {
		t.Errorf("queue.db user_version = %d, want a tombstone an older shmem refuses", got)
	}
}

// Revert writes the queue back to pending/queue.db in order, after
// which local.db can go. A second revert, after an empty local.db has reappeared,
// leaves the restored file alone.
func TestRevertRestoresLegacyQueue(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	q, err := OpenAt(loc)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"k1", "k2"} {
		if _, err := q.db.Exec(`INSERT INTO push_queue (dedup_key, content, source, timestamp) VALUES (?, 'c', 'user', '2026-01-02T03:04:05Z')`, k); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()

	legacy := filepath.Join(root, "pending", "queue.db")
	keys := func() string {
		t.Helper()
		db, err := sql.Open("sqlite", legacy)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.Query(`SELECT dedup_key FROM queue ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			got = append(got, k)
		}
		return strings.Join(got, ",")
	}

	if did, err := Revert(loc); err != nil || !did {
		t.Fatalf("revert = %v, %v; want the queue written", did, err)
	}
	if got := keys(); got != "k1,k2" {
		t.Errorf("queue.db = %q, want k1,k2", got)
	}
	if got := readUserVersion(t, legacy); got != legacySchemaVersion {
		t.Errorf("queue.db user_version = %d, want %d", got, legacySchemaVersion)
	}
	if err := accountdb.RemoveLocal(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, LocalDBFile)); err == nil {
		t.Error("local.db should be gone once the queue is out of it")
	}

	// An empty local.db beside the restored file.
	empty, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	empty.Close()
	if did, err := Revert(loc); err != nil || did {
		t.Fatalf("second revert = %v, %v; want nothing written", did, err)
	}
	if got := keys(); got != "k1,k2" {
		t.Errorf("queue.db after a second revert = %q, want k1,k2", got)
	}
}
