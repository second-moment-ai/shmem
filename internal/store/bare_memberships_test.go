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

// seedFact stores a fact owned by owner and places it in each project.
func seedFact(t *testing.T, st *FactStore, owner string, projects ...string) types.FactID {
	t.Helper()
	f := types.Fact{
		ID: types.NewFactID(), Content: "fact owned by " + owner, Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: owner, OwnerUser: owner,
		Metadata: map[string]string{ViaKey: ViaPull},
	}
	if err := st.Add(f); err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if _, err := st.AddMembership(f.ID, p, owner, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	return f.ID
}

func projectsOf(t *testing.T, st *FactStore, id types.FactID) []string {
	t.Helper()
	ms, err := st.MembershipsOf(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		out = append(out, m.Project)
	}
	slices.Sort(out)
	return out
}

func setUserVersion(t *testing.T, dir string, v int) {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(forgetSchemaSteps); err != nil {
		t.Fatal(err)
	}
}

// Upgrading a v2 store drops a bare membership only where the same
// fact also holds the qualified "<owner>/<name>" membership — the pair
// an old `pull --project OWNER/NAME` (or the memberships backfill) left
// on a swept replica. Everything else is left alone, and no fact is
// deleted.
func TestMigrateRedundantBareMemberships(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	redundant := seedFact(t, st, "sparks", "shmem", "sparks/shmem")
	bareOnly := seedFact(t, st, "sparks", "shmem-team")             // teammate's fact in the caller's own space
	own := seedFact(t, st, "dan", "shmem")                          // the caller's own fact
	otherOwner := seedFact(t, st, "sparks", "notes", "alice/notes") // qualified row names a different space
	multi := seedFact(t, st, "sparks", "shmem", "sparks/shmem", "shmem-team")
	before, _ := st.Len()
	st.Close()

	setUserVersion(t, dir, 2)
	st, err = Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	check := func() {
		t.Helper()
		for _, c := range []struct {
			name string
			id   types.FactID
			want []string
		}{
			{"redundant bare row", redundant, []string{"sparks/shmem"}},
			{"bare-only foreign row", bareOnly, []string{"shmem-team"}},
			{"own fact", own, []string{"shmem"}},
			{"other owner's qualified row", otherOwner, []string{"alice/notes", "notes"}},
			{"redundant beside a real placement", multi, []string{"shmem-team", "sparks/shmem"}},
		} {
			if got := projectsOf(t, st, c.id); !slices.Equal(got, c.want) {
				t.Errorf("%s: memberships = %v, want %v", c.name, got, c.want)
			}
		}
		if after, _ := st.Len(); after != before {
			t.Errorf("fact count %d -> %d: the migration must not delete facts", before, after)
		}
		if got := userVersion(t, filepath.Join(dir, "shmem.db")); got != CurrentSchemaVersion {
			t.Errorf("user_version = %d, want %d", got, CurrentSchemaVersion)
		}
	}
	check()
	st.Close()

	// Idempotent: running the upgrade again changes nothing.
	setUserVersion(t, dir, 2)
	st, err = Open(dir)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	check()
	st.Close()
}

// The cleanup is a one-time upgrade step, not a per-open scan: a store
// already at the current version is opened without it.
func TestMigrateRedundantBareMemberships_NotRerunAtCurrentVersion(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := seedFact(t, st, "sparks", "shmem", "sparks/shmem")
	st.Close()

	st, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got := projectsOf(t, st, id); !slices.Equal(got, []string{"shmem", "sparks/shmem"}) {
		t.Errorf("memberships = %v: the migration ran on a current-version open", got)
	}
}
