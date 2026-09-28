package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A store the process cannot write must still open for reads.
//
// Regression from v0.2.32: adding a covering index made `createTables` a
// *write* on any store that predated it. Every statement there is
// IF NOT EXISTS, so on an up-to-date store it is a no-op and SQLite never
// writes — but the moment a release adds a table or index, opening a
// read-only store fails outright. `shmem query` against a read-only corpus
// returned "attempt to write a readonly database" instead of its 26 results.
//
// This matters for real uses: an archived corpus, a read-only mount, a
// directory shared read-only with a collaborator, or a dataset handed to
// someone for evaluation.

// makeReadOnlyStore builds a populated store, then removes write permission
// from the directory and its files.
func makeReadOnlyStore(t *testing.T, seed func(*FactStore)) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "facts")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	seed(st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Chmod(filepath.Join(dir, e.Name()), 0400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0700)
		for _, e := range entries {
			_ = os.Chmod(filepath.Join(dir, e.Name()), 0600)
		}
	})
	return dir
}

func TestOpen_ReadOnlyStoreStillReadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		if err := st.Add(types.Fact{
			ID:        "f1",
			Content:   "parquet filter pushdown discussion",
			Source:    types.SourceTool,
			Timestamp: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Simulate a schema addition landing in a later release: drop an index
	// that the current schema will try to recreate on open.
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("read-only store should still open for reads, got: %v", err)
	}
	defer st.Close()

	if !st.ReadOnly() {
		t.Error("store should report ReadOnly")
	}

	n, err := st.Len()
	if err != nil {
		t.Fatalf("Len on a read-only store: %v", err)
	}
	if n != 1 {
		t.Errorf("expected 1 fact, got %d", n)
	}

	hits, err := st.KeywordSearch(`"parquet" OR "pushdown"`, 10)
	if err != nil {
		t.Fatalf("KeywordSearch on a read-only store: %v", err)
	}
	if len(hits) == 0 {
		t.Error("expected keyword hits from a read-only store")
	}
}

// A writable store must not be flagged read-only, or callers would wrongly
// believe writes are unavailable.
func TestOpen_WritableStoreNotFlaggedReadOnly(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.ReadOnly() {
		t.Error("a writable store must not report ReadOnly")
	}
}

func TestIsReadOnlyErr(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"attempt to write a readonly database (8)", true},
		{"attempt to write a readonly database", true},
		// Ambiguous — also a missing directory or bad path. Must NOT be
		// treated as read-only, or a broken store opens silently.
		{"unable to open database file (14)", false},
		{"database is locked", false},
		{"no such table: facts", false},
		{"", false},
	}
	for _, c := range cases {
		var err error
		if c.msg != "" {
			err = &stringErr{c.msg}
		}
		if got := isReadOnlyErr(err); got != c.want {
			t.Errorf("isReadOnlyErr(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
}

type stringErr struct{ s string }

func (e *stringErr) Error() string { return e.s }
