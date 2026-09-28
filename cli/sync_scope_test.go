package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// Hosted sync must never touch a database the user didn't point it at.
//
// The bug: every read command calls pullIfHosted on whatever DB it opened,
// including one named by `-t`. Reading a curated 79,523-fact corpus with
// `shmem ask -t ./corpus` pulled the user's own hosted memory INTO that
// corpus — four unrelated facts landed in a dataset being prepared for an
// outside advisor. The write direction is worse: `shmem add -t ./scratch`
// pushes a scratch tree's facts out to the user's real remote.
//
// The pull also advances a sync cursor keyed on remote URL alone, so a pull
// into a scratch tree makes the ACTIVE DB skip that window forever.

// hostedTestEnv points SHMEM_ROOT at a temp dir with a configured remote, so
// the hosted path is live but nothing touches the developer's real config.
func hostedTestEnv(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	remotes := map[string]any{
		"version": 1,
		"default": "origin",
		"remotes": map[string]any{
			"origin": map[string]any{
				"url":   "https://example.invalid/mcp",
				"token": "sk-test",
			},
		},
	}
	data, err := json.Marshal(remotes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func openTestDB(t *testing.T, path string) *db.MemoryDB {
	t.Helper()
	memDB, err := db.Open(path, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	return memDB
}

// The reported failure, as a test: a DB reached via -t must get no sync.
func TestOpenHostedSync_SkipsNonActiveDB(t *testing.T) {
	hostedTestEnv(t)
	corpus := filepath.Join(t.TempDir(), "corpus-tree")
	t.Setenv("SHMEM_TREE_PATH", filepath.Join(t.TempDir(), "active-db"))

	synced, closer := openHostedSync(openTestDB(t, corpus))
	defer closer()

	if synced != nil {
		t.Fatal("hosted sync must not attach to a database other than the active one — " +
			"this is what pulled the user's memory into a curated corpus")
	}
}

// The guard must not disable sync for everyone: the active DB still syncs.
func TestOpenHostedSync_AttachesToActiveDB(t *testing.T) {
	hostedTestEnv(t)
	active := filepath.Join(t.TempDir(), "active-db")
	t.Setenv("SHMEM_TREE_PATH", active)

	synced, closer := openHostedSync(openTestDB(t, active))
	defer closer()

	// The remote is unreachable (example.invalid), which is fine — sync.New
	// still returns a usable orchestrator that queues writes. What matters
	// is that the guard didn't reject the active DB.
	if synced == nil {
		t.Fatal("the active database must still sync; the guard is too broad")
	}
}

// A local-only user has nothing to sync, so `-t` must stay silent rather
// than warning about a remote they never configured.
func TestOpenHostedSync_NoRemoteIsSilentForNonActiveDB(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir()) // no remotes.json
	corpus := filepath.Join(t.TempDir(), "corpus-tree")
	t.Setenv("SHMEM_TREE_PATH", filepath.Join(t.TempDir(), "active-db"))

	synced, closer := openHostedSync(openTestDB(t, corpus))
	defer closer()

	if synced != nil {
		t.Fatal("no remote configured means no sync")
	}
}

func TestIsActiveDB(t *testing.T) {
	active := filepath.Join(t.TempDir(), "active-db")
	t.Setenv("SHMEM_TREE_PATH", active)

	if !isActiveDB(openTestDB(t, active)) {
		t.Error("the active path should be recognized as active")
	}

	other := filepath.Join(t.TempDir(), "other-db")
	if isActiveDB(openTestDB(t, other)) {
		t.Error("an unrelated path must not be treated as active")
	}

	// Nil is not active: skipping sync degrades to a stale read, while
	// syncing the wrong database corrupts data.
	if isActiveDB(nil) {
		t.Error("nil database must not be treated as active")
	}
}

// `-t` pointing at the active DB by a different spelling — a trailing
// slash, a relative path, a symlink — is still the active DB and must keep
// syncing. Otherwise the guard silently turns hosted mode off for anyone
// who types the path out.
func TestIsActiveDB_PathSpellingsResolveToSame(t *testing.T) {
	base := t.TempDir()
	active := filepath.Join(base, "active-db")
	t.Setenv("SHMEM_TREE_PATH", active)
	openTestDB(t, active) // materialize it on disk so symlinks resolve

	link := filepath.Join(base, "link-to-active")
	if err := os.Symlink(active, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	for _, spelling := range []string{active, active + "/", link} {
		if !isActiveDB(openTestDB(t, spelling)) {
			t.Errorf("%q should resolve to the active DB", spelling)
		}
	}
}
