package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// writeLegacyTaggedStore creates a pre-memberships store in dir: facts
// carry the legacy project column, there is no memberships table, and
// the database is stamped with version v. tags maps fact id to its
// legacy project tag.
func writeLegacyTaggedStore(t *testing.T, dir string, v int, tags map[string]string) {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db")+"?_journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`
		CREATE TABLE facts (
			id           TEXT PRIMARY KEY,
			content      TEXT NOT NULL,
			source       TEXT NOT NULL,
			timestamp    TEXT NOT NULL,
			metadata     TEXT,
			created_at   TEXT NOT NULL DEFAULT (datetime('now')),
			caller_user  TEXT NOT NULL DEFAULT '',
			caller_agent TEXT NOT NULL DEFAULT '',
			project      TEXT NOT NULL DEFAULT '',
			scope        TEXT NOT NULL DEFAULT 'private',
			shared_with  TEXT NOT NULL DEFAULT '',
			owner_user   TEXT NOT NULL DEFAULT '',
			remote_id    TEXT NOT NULL DEFAULT ''
		)`); err != nil {
		t.Fatal(err)
	}
	for id, project := range tags {
		if _, err := raw.Exec(
			`INSERT INTO facts (id, content, source, timestamp, caller_user, owner_user, project)
			 VALUES (?, 'c', 'user', ?, 'alice@host', 'alice@host', ?)`,
			id, time.Now().Format(time.RFC3339Nano), project,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
		t.Fatal(err)
	}
}

func membershipRows(t *testing.T, st *FactStore, id string) []string {
	t.Helper()
	return projectsOf(t, st, types.FactID(id))
}

// A pre-memberships store (v0 or v1) is backfilled from the legacy
// project column once. After that the store is v3, and a bare
// membership removed from a legacy-tagged fact stays removed across
// reopens even though the column still carries the old tag.
func TestMembershipsBackfill_RemovalSurvivesReopen(t *testing.T) {
	for _, v := range []int{0, 1} {
		t.Run(fmt.Sprintf("v%d", v), func(t *testing.T) {
			dir := t.TempDir()
			writeLegacyTaggedStore(t, dir, v, map[string]string{
				"tagged": "shmem-perf", "kept": "shmem-perf", "explicit-default": "default",
			})

			st, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := membershipRows(t, st, "tagged"); !slices.Equal(got, []string{"shmem-perf"}) {
				t.Fatalf("tagged after first open = %v, want [shmem-perf]", got)
			}
			if got := membershipRows(t, st, "explicit-default"); len(got) != 0 {
				t.Errorf("'default' tag became membership rows %v, want none", got)
			}
			if ok, err := st.RemoveMembership("tagged", "shmem-perf"); err != nil || !ok {
				t.Fatalf("RemoveMembership = %v, %v", ok, err)
			}
			st.Close()

			for i := range 3 {
				st, err := Open(dir)
				if err != nil {
					t.Fatalf("reopen %d: %v", i, err)
				}
				if got := membershipRows(t, st, "tagged"); len(got) != 0 {
					t.Errorf("reopen %d: removed membership came back: %v", i, got)
				}
				if got := membershipRows(t, st, "kept"); !slices.Equal(got, []string{"shmem-perf"}) {
					t.Errorf("reopen %d: kept = %v, want [shmem-perf]", i, got)
				}
				st.Close()
				if got := userVersion(t, filepath.Join(dir, "shmem.db")); got != CurrentSchemaVersion {
					t.Errorf("reopen %d: user_version = %d, want %d", i, got, CurrentSchemaVersion)
				}
			}
		})
	}
}

// A store already past the memberships migration never re-reads the
// legacy column, even when it still carries tags with no membership.
func TestMembershipsBackfill_NotRerunOnMigratedStore(t *testing.T) {
	dir := t.TempDir()
	writeLegacyTaggedStore(t, dir, CurrentSchemaVersion, map[string]string{"tagged": "shmem-perf"})

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got := membershipRows(t, st, "tagged"); len(got) != 0 {
		t.Errorf("v%d store was backfilled from the legacy column: %v", CurrentSchemaVersion, got)
	}
}
