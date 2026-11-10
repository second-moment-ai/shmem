package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// recordLostSpace writes a lost space into this root's sync state.
func recordLostSpace(t *testing.T, space string, removed int) {
	t.Helper()
	store, err := remotes.Load()
	if err != nil {
		t.Fatal(err)
	}
	r, _ := store.DefaultRemote()
	state, err := sync.LoadState(filepath.Join(os.Getenv("SHMEM_ROOT"), ".sync"), r.URL)
	if err != nil {
		t.Fatal(err)
	}
	state.LostSpaces = append(state.LostSpaces, sync.LostSpace{Space: space, Removed: removed, At: time.Now()})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
}

// The machine's own get_stats names a space it lost.
func TestGetStats_LocalShowsLostSpaces(t *testing.T) {
	localInstall(t)
	recordLostSpace(t, "alice/notes", 20000)
	defer EnableLocalSync()()
	got, err := GetStats(llm.NewMockLLM(), RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "alice/notes is no longer shared with you; sync removed 20000 of its facts") {
		t.Errorf("get_stats = %q, want the lost-space notice", got)
	}
}

// An authenticated caller on a server whose host is itself signed in
// must never see the host's sync state.
func TestGetStats_AuthenticatedCallerNeverSeesHostLostSpaces(t *testing.T) {
	localInstall(t)
	recordLostSpace(t, "alice/notes", 20000)
	defer EnableLocalSync()()
	got, err := GetStats(llm.NewMockLLM(), RequestScope{User: "bob", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "alice/notes") {
		t.Errorf("an authenticated caller's get_stats shows the host's lost spaces: %q", got)
	}
}
