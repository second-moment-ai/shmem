package cli

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// openActiveFactStore must open the store db.Open uses (<db>/facts/),
// not <db>/ itself. The wrong path silently creates an empty sibling
// store, which made whoami's owner listing and migrate-owner-identity
// read zero facts on real databases.
func TestOpenActiveFactStore_SeesUnifiedLayoutFacts(t *testing.T) {
	root := withShmemRoot(t)

	seeded, err := store.Open(filepath.Join(root, "db", "facts"))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := seeded.Add(types.Fact{
		ID:        types.NewFactID(),
		Content:   "owned fact",
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		OwnerUser: "alice@laptop",
	}); err != nil {
		t.Fatalf("seed fact: %v", err)
	}
	seeded.Close()

	s, err := openActiveFactStore()
	if err != nil {
		t.Fatalf("openActiveFactStore: %v", err)
	}
	defer s.Close()

	local, _, err := s.OwnerCounts()
	if err != nil {
		t.Fatalf("OwnerCounts: %v", err)
	}
	if local["alice@laptop"] != 1 {
		t.Errorf("local owners = %v, want alice@laptop:1 (wrong store opened?)", local)
	}
	// The buggy path left an empty <db>/shmem.db behind; make sure the
	// fixed helper does not recreate it.
	if _, err := os.Stat(filepath.Join(root, "db", "shmem.db")); !os.IsNotExist(err) {
		t.Errorf("stray %s created (helper opened the DB dir itself)", filepath.Join(root, "db", "shmem.db"))
	}
}

// withShmemRoot points SHMEM_ROOT at a temp dir for the duration of a test and
// creates the projects/ subdir. Returns the root path. Previously lived in
// admin_migrate_test.go, which went with the legacy migration command.
func withShmemRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0700); err != nil {
		t.Fatalf("mkdir projects: %v", err)
	}
	return root
}

// stampDrift decides whether the share pre-flight warns: only facts
// still owned by the device-qualified stamp are actionable. After a
// completed backfill the stamp/account difference is permanent
// provenance and must not keep suggesting a migration.
func TestStampDrift(t *testing.T) {
	root := withShmemRoot(t)
	// No database at all: unreadable, so unknown.
	if got := stampDrift("alice@laptop"); got != -1 {
		t.Errorf("missing database: stampDrift = %d, want -1 (unknown)", got)
	}

	s, err := store.Open(filepath.Join(root, "db", "facts"))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	// A readable store with no locally-authored facts (fresh machine, or
	// replicas only) has nothing to backfill: no drift, no warning.
	if got := stampDrift("alice@laptop"); got != 0 {
		t.Errorf("empty store: stampDrift = %d, want 0", got)
	}
	add := func(owner string) {
		t.Helper()
		if err := s.Add(types.Fact{
			ID:        types.NewFactID(),
			Content:   "fact by " + owner,
			Source:    types.SourceUser,
			Timestamp: time.Now(),
			OwnerUser: owner,
		}); err != nil {
			t.Fatalf("seed fact: %v", err)
		}
	}
	add("alice")
	s.Close()
	if got := stampDrift("alice@laptop"); got != 0 {
		t.Errorf("backfilled store: stampDrift = %d, want 0", got)
	}

	s, err = store.Open(filepath.Join(root, "db", "facts"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	add("alice@laptop")
	s.Close()
	if got := stampDrift("alice@laptop"); got != 1 {
		t.Errorf("drifted store: stampDrift = %d, want 1", got)
	}
}

// A stamp whose only facts have unreadable metadata isn't another
// account's: migrate-owner-identity says why it can't rename them, and
// whoami counts them as drift rather than reporting a finished backfill.
func TestMalformedMetadataIsNotAReplica(t *testing.T) {
	root := withShmemRoot(t)
	seeded, err := store.Open(filepath.Join(root, "db", "facts"))
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	id := types.NewFactID()
	if err := seeded.Add(types.Fact{ID: id, Content: "note", Source: types.SourceUser, Timestamp: time.Now(),
		OwnerUser: "alice@laptop", Metadata: map[string]string{"k": "v"}}); err != nil {
		t.Fatalf("seed fact: %v", err)
	}
	seeded.Close()
	raw, err := sql.Open("sqlite", filepath.Join(root, "db", "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE facts SET metadata = 'not json' WHERE id = ?`, string(id)); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	local, replicas, malformed, err := ownerCounts()
	if err != nil {
		t.Fatal(err)
	}
	if local["alice@laptop"] != 0 || replicas["alice@laptop"] != 0 || malformed["alice@laptop"] != 1 {
		t.Errorf("local=%v replicas=%v malformed=%v; want the row counted apart", local, replicas, malformed)
	}
	if ids := malformedIDs("alice@laptop"); len(ids) != 1 || ids[0] != string(id) {
		t.Errorf("malformedIDs = %v, want [%s]", ids, id)
	}
	err = runMigrateOwnerIdentity(&cobra.Command{}, "alice@laptop", "alice@example.com", false)
	if err == nil || !strings.Contains(err.Error(), "unreadable metadata") || strings.Contains(err.Error(), "another account") {
		t.Errorf("migrate-owner-identity --from the stamp: %v", err)
	}
}
