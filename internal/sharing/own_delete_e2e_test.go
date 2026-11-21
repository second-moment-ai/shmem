package sharing_test

import (
	"context"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// pull runs the client's own-root pull, as a read would.
func (c e2eClient) pull(t *testing.T) {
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
	if err := synced.PullThenRead(context.Background()); err != nil {
		t.Fatalf("pull: %v", err)
	}
}

// capture writes a fact on the client and pushes it to its server root.
func (c e2eClient) capture(t *testing.T, content string) types.FactID {
	t.Helper()
	return c.captureAt(t, content, time.Now())
}

// captureAt is capture with the fact dated ts, as a machine whose clock
// reads ts would date it.
func (c e2eClient) captureAt(t *testing.T, content string, ts time.Time) types.FactID {
	t.Helper()
	c.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	synced, closeSync := sync.OpenHosted(memDB, "")
	defer closeSync()
	id, err := synced.InsertFact(types.Fact{ID: types.NewFactID(), Content: content,
		Source: types.SourceUser, Timestamp: ts, CallerUser: c.user})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := synced.FlushPending(context.Background()); err != nil {
		t.Fatalf("push: %v", err)
	}
	memDB.Save()
	return id
}

// The same account on two machines: a fact deleted on one leaves the
// other on its next pull, whichever machine wrote it and whether or not
// it was ever shared. The delete record never surfaces as a fact.
func TestDelete_OwnDeleteReachesOtherMachine(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	laptop := w.alice
	desktop := e2eClient{user: "alice", root: t.TempDir()}
	url := remoteURL(t, laptop)
	desktop.use(t)
	if err := remotes.Add("hosted", url, "sk-alice"); err != nil {
		t.Fatal(err)
	}

	fromLaptop := laptop.capture(t, "unshared note written on the laptop")
	fromDesktop := desktop.capture(t, "unshared note written on the desktop")
	laptop.pull(t)
	desktop.pull(t)
	for _, c := range []e2eClient{laptop, desktop} {
		for _, id := range []types.FactID{fromLaptop, fromDesktop, w.fact} {
			if !c.has(t, id) {
				t.Fatalf("setup: %s lacks %s after pulling", c.root, id)
			}
		}
	}

	// The laptop deletes its own note, the desktop's note, and the
	// shared fact, within the second of the facts just pulled.
	if _, err := laptop.publisher(t).Delete([]string{string(fromLaptop), string(fromDesktop), string(w.fact)}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	desktop.pull(t)
	for _, id := range []types.FactID{fromLaptop, fromDesktop, w.fact} {
		if desktop.has(t, id) {
			t.Errorf("the desktop kept %s after its owner deleted it on the laptop", id)
		}
	}

	// The delete record is bookkeeping: not stored on the desktop, and
	// never a recall result on either side.
	desktop.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range all {
		if sync.IsDeleteEvent(f) {
			t.Errorf("the desktop stored the delete event %s", f.ID)
		}
	}
	server, err := db.Open(w.aliceServerRoot+"/db", llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	res, err := server.Recall("share-event delete fact(s) by alice", 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Facts {
		if f.Metadata["kind"] == "share-event" {
			t.Errorf("recall on the server returned share-event %q", f.Content)
		}
	}
}

// remoteURL is the test server the client's "hosted" remote points at.
func remoteURL(t *testing.T, c e2eClient) string {
	t.Helper()
	c.use(t)
	store, err := remotes.Load()
	if err != nil {
		t.Fatal(err)
	}
	r, ok := store.Get("hosted")
	if !ok {
		t.Fatal("no hosted remote")
	}
	return r.URL
}
