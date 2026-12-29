package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/projects"
)

// seedLegacyDBs creates <root>/projects/<name>/facts/shmem.db so
// HasLegacyPerProjectDBs sees a pre-v0.1.33 install, and points SHMEM_ROOT at
// it for the duration of the test.
func seedLegacyDBs(t *testing.T, name string) {
	t.Helper()
	root := t.TempDir()
	if name != "" {
		dir := filepath.Join(root, "projects", name, "facts")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "shmem.db"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SHMEM_ROOT", root)
}

// The notice must never tell anyone the legacy directories are safe to remove.
// A non-empty unified store proves some facts are in it, not that the legacy
// facts are — and with the in-place migration gone, nothing can establish
// that. Deleting them is irreversible, so the cost of the wrong reassurance is
// permanent data loss.
func TestLegacyDirsNotice_NeverClaimsDeletionIsSafe(t *testing.T) {
	for _, factCount := range []int{0, 1, 318000} {
		seedLegacyDBs(t, "hermes-main")
		got := legacyDirsNotice(factCount)
		if got == "" {
			t.Fatalf("factCount=%d: legacy databases present, expected a notice", factCount)
		}
		for _, banned := range []string{"safe to delete", "safe to remove", "already migrated"} {
			if strings.Contains(strings.ToLower(got), banned) {
				t.Errorf("factCount=%d: notice claims %q, which the code cannot verify:\n%s",
					factCount, banned, got)
			}
		}
	}
}

func TestLegacyDirsNotice_EmptyStoreSaysWhereTheDataIs(t *testing.T) {
	seedLegacyDBs(t, "hermes-main")
	got := legacyDirsNotice(0)
	// The test's root is not ~/.shmem: the notice names the directory the
	// databases are really in.
	if where := config.TildePath(projects.GetProjectsRoot()); !strings.Contains(got, where+"/") {
		t.Errorf("notice must say where the data is (%s), got:\n%s", where, got)
	}
	if strings.Contains(got, "migrate-to-unified") {
		t.Errorf("notice names a command that no longer exists, got:\n%s", got)
	}
}

// A populated store must still be told the directories exist — they are
// unreadable either way — but in terms that do not imply their contents are
// duplicated elsewhere.
func TestLegacyDirsNotice_PopulatedStoreAdmitsUncertainty(t *testing.T) {
	seedLegacyDBs(t, "hermes-main")
	got := legacyDirsNotice(318000)
	if !strings.Contains(got, "cannot tell") {
		t.Errorf("notice must admit it cannot verify the contents were copied, got:\n%s", got)
	}
}

func TestLegacyDirsNotice_QuietWithoutLegacyDBs(t *testing.T) {
	seedLegacyDBs(t, "")
	for _, factCount := range []int{0, 318000} {
		if got := legacyDirsNotice(factCount); got != "" {
			t.Errorf("factCount=%d: no legacy databases, expected silence, got:\n%s", factCount, got)
		}
	}
}
