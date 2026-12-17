package sharing_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// newDesktop adds a second machine on alice's account to the world.
func newDesktop(t *testing.T, w e2eWorld) e2eClient {
	t.Helper()
	url := remoteURL(t, w.alice)
	desktop := e2eClient{user: "alice", root: t.TempDir()}
	desktop.use(t)
	if err := remotes.Add("hosted", url, "sk-alice"); err != nil {
		t.Fatal(err)
	}
	return desktop
}

// fetched runs the client's own-root pull and counts the facts the
// server sent.
func (c e2eClient) fetched(t *testing.T) int {
	t.Helper()
	c.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	synced, closeSync := sync.OpenHosted(memDB, "")
	if synced == nil {
		t.Fatal("no hosted remote configured")
	}
	defer closeSync()
	n := 0
	err = synced.PullThenRead(context.Background(), sync.PullOptions{
		OnPage: func(p sync.PullPageStats) { n += p.Fetched },
	})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	return n
}

func (c e2eClient) syncState(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.root, ".sync", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func (c e2eClient) writeSyncState(t *testing.T, st map[string]any) {
	t.Helper()
	data, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(c.root, ".sync", "state.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// A machine whose clock runs ahead dates its facts in the future. The
// other machine's pull cursor must not pass what reaches the server
// after one of them dated by a correct clock, such as the delete event
// the server writes when a fact is deleted.
func TestPull_FutureDatedFactDoesNotHideLaterFacts(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	skewed := w.alice
	desktop := newDesktop(t, w)

	note := skewed.capture(t, "a note deleted later")
	future := skewed.captureAt(t, "written on a machine an hour fast", time.Now().Add(time.Hour))
	desktop.pull(t)
	if !desktop.has(t, future) || !desktop.has(t, note) {
		t.Fatalf("setup: the desktop lacks the pulled facts")
	}

	if _, err := skewed.publisher(t).Delete([]string{string(note)}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	desktop.pull(t)
	if desktop.has(t, note) {
		t.Errorf("the desktop never saw a delete made after a future-dated fact")
	}
}

// A machine whose saved cursor is a fact timestamp, from before the
// arrival cursor, switches without downloading facts it already has or
// skipping new ones, and pulls by arrival from then on.
func TestPull_TimestampCursorMigrates(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	laptop := w.alice
	desktop := newDesktop(t, w)

	for _, content := range []string{"old one", "old two", "old three"} {
		laptop.captureAt(t, content, time.Now().Add(-2*time.Hour))
	}
	desktop.pull(t)

	// Rewrite the desktop's state as an older client left it.
	st := desktop.syncState(t)
	delete(st, "pull_seq")
	delete(st, "pull_floor")
	st["last_sync"] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	desktop.writeSyncState(t, st)

	fresh := laptop.capture(t, "written after the upgrade")
	server, err := db.Open(w.aliceServerRoot+"/db", llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	recent, err := server.Store.FactsSince(time.Now().Add(-time.Hour-time.Second), 0, "")
	server.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := desktop.fetched(t); got != len(recent) {
		t.Errorf("migrating pull fetched %d facts, want the %d stamped since the old cursor", got, len(recent))
	}
	if !desktop.has(t, fresh) {
		t.Errorf("the migrating pull skipped a new fact")
	}
	st = desktop.syncState(t)
	if _, ok := st["pull_seq"]; !ok {
		t.Errorf("no arrival cursor saved after the migrating pull: %v", st)
	}
	if _, ok := st["pull_floor"]; ok {
		t.Errorf("floor kept after the walk reached the end: %v", st["pull_floor"])
	}

	// From here on, an old-dated fact that arrives late is pulled too.
	late := laptop.captureAt(t, "queued offline, pushed late", time.Now().Add(-3*time.Hour))
	if got := desktop.fetched(t); got != 1 {
		t.Errorf("next pull fetched %d facts, want 1", got)
	}
	if !desktop.has(t, late) {
		t.Errorf("a late-arriving old fact was skipped")
	}
}

// A cursor saved against a store the server has since replaced counts
// arrivals in another sequence; the pull starts the walk over instead
// of resuming mid-store, even when the new store has passed the cursor.
func TestPull_ReplacedStoreRestartsWalk(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	laptop := w.alice
	desktop := newDesktop(t, w)

	laptop.capture(t, "first note")
	laptop.capture(t, "second note")
	desktop.pull(t)

	// The desktop's cursor is as far along as the server's sequence, so
	// only the epoch tells it the sequence is another store's.
	st := desktop.syncState(t)
	if st["pull_epoch"] == nil || st["pull_epoch"] == "" {
		t.Fatalf("no store epoch saved with the cursor: %v", st)
	}
	st["pull_epoch"] = "from-a-replaced-store"
	st["last_sync"] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	desktop.writeSyncState(t, st)

	if got := desktop.fetched(t); got < 2 {
		t.Errorf("pull after a store replacement fetched %d facts, want the walk restarted", got)
	}
	if st = desktop.syncState(t); st["pull_epoch"] == "from-a-replaced-store" {
		t.Errorf("the replaced store's epoch was kept")
	}
}
