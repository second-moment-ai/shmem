package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func userVersion(t *testing.T, dbPath string) int {
	t.Helper()
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var v int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// A fresh store is stamped with the current schema version on open.
func TestSchemaVersion_StampsFreshStore(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st.Close()
	if got := userVersion(t, filepath.Join(dir, "shmem.db")); got != CurrentSchemaVersion {
		t.Errorf("user_version = %d, want %d", got, CurrentSchemaVersion)
	}
}

// A pre-guard database (user_version 0, the state of every store in the
// field today) opens normally and gets stamped — never refused.
func TestSchemaVersion_UpgradesUnstamped(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Add(types.Fact{ID: types.NewFactID(), Content: "hi", Source: types.SourceUser}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Force it back to the unstamped state.
	dbPath := filepath.Join(dir, "shmem.db")
	raw, _ := sql.Open("sqlite", dbPath)
	raw.Exec("PRAGMA user_version = 0")
	raw.Close()

	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("unstamped store must open: %v", err)
	}
	defer st2.Close()
	if got := userVersion(t, dbPath); got != CurrentSchemaVersion {
		t.Errorf("user_version after reopen = %d, want %d", got, CurrentSchemaVersion)
	}
}

// A database stamped NEWER than this binary understands is refused —
// with no migration, no schema mutation.
func TestSchemaVersion_RefusesNewer(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	dbPath := filepath.Join(dir, "shmem.db")

	// Stamp it as a far-future schema and capture the exact table shape.
	raw, _ := sql.Open("sqlite", dbPath)
	raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion+7))
	before := tableSQL(t, raw)
	raw.Close()

	_, err = Open(dir)
	if err == nil {
		t.Fatal("expected refusal opening a newer-schema database")
	}
	if !strings.Contains(err.Error(), "newer version of shmem") {
		t.Errorf("error = %q, want a version-mismatch refusal", err)
	}

	// The refused open must not have touched the schema (no migration).
	raw2, _ := sql.Open("sqlite", dbPath)
	after := tableSQL(t, raw2)
	stillNewer := 0
	raw2.QueryRow("PRAGMA user_version").Scan(&stillNewer)
	raw2.Close()
	if before != after {
		t.Errorf("schema mutated by a refused open:\nbefore: %s\nafter:  %s", before, after)
	}
	if stillNewer != CurrentSchemaVersion+7 {
		t.Errorf("user_version changed by a refused open: %d", stillNewer)
	}
}

func tableSQL(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query("SELECT sql FROM sqlite_master WHERE type='table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		all = append(all, s.String)
	}
	return strings.Join(all, "\n")
}

// Reopening a store already at the current schema version must not write
// — a spurious PRAGMA user_version bumps data_version and invalidates a
// sibling process's cache (internal/db/cache.go) on every plain read.
func TestSchemaVersion_ReopenDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	dbPath := filepath.Join(dir, "shmem.db")

	// An independent connection observes cross-process writes via
	// data_version.
	obs, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()
	dataVersion := func() int {
		var v int
		if err := obs.QueryRow("PRAGMA data_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := dataVersion()

	// A reopen of an already-current store (the `shmem query` hot path).
	st2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()

	if after := dataVersion(); after != before {
		t.Errorf("reopen of a current store bumped data_version %d → %d (spurious write)", before, after)
	}
}
