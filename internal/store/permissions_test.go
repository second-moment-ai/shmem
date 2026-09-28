package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// The fact store holds everything shmem knows. CLAUDE.md's Security section
// promises "All data files written with 0600, directories with 0700", but
// SQLite creates shmem.db and its WAL/SHM siblings itself, under the process
// umask — typically 022, yielding 0644. A user reported the discrepancy on a
// 318,000-fact store, and it reproduced on a maintainer machine.
//
// The 0700 parent directory means this was defense-in-depth rather than an
// open door on a single-user box. It still matters: directory copies, backups,
// and restores into looser parents all carry the file mode with them, and a
// documented security property that isn't true is its own defect.

func TestOpen_DataFilesAre0600(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Write and read so WAL/SHM definitely exist and have been used.
	if err := st.Add(types.Fact{
		ID:        "f1",
		Content:   "a fact worth protecting",
		Source:    types.SourceUser,
		Timestamp: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Len(); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(dir, "shmem.db")
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			continue // -shm/-wal may be checkpointed away; only check what exists
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Errorf("%s has mode %#o, want 0600", filepath.Base(p), got)
		}
	}

	// The directory guarantee should hold too.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0700 {
		t.Errorf("store dir has mode %#o, want 0700", got)
	}
}

// Reopening an existing store created with loose modes must tighten them —
// this is the upgrade path for every store already on disk at 0644.
func TestOpen_TightensExistingLooseModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Add(types.Fact{
		ID:        "f1",
		Content:   "existing fact",
		Source:    types.SourceUser,
		Timestamp: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Simulate a store created before this fix.
	dbPath := filepath.Join(dir, "shmem.db")
	if err := os.Chmod(dbPath, 0644); err != nil {
		t.Fatal(err)
	}

	st2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Errorf("reopen left mode %#o, want 0600 — existing stores would stay world-readable", got)
	}
}
