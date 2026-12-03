package sharing_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// syncAll runs the client's full read-time sync: the own-root fact and
// membership pull, then the shared-project sweep.
func (c e2eClient) syncAll(t *testing.T) {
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
	time.Sleep(5 * time.Millisecond) // clear the sweep debounce
	if err := synced.PullThenRead(context.Background()); err != nil {
		t.Fatalf("pull: %v", err)
	}
	if n, err := synced.Queued(); err != nil || n != 0 {
		t.Errorf("bob's push queue holds %d (err %v); share events are never queued", n, err)
	}
	unpushed, _, err := synced.Unpushed(c.user)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range unpushed {
		if f.Metadata["kind"] == "share-event" {
			t.Errorf("share event %s is a push candidate", f.ID)
		}
	}
}

// logRows counts bob's local share-log rows for event on fact into target.
func logRows(t *testing.T, p sharing.Publisher, event, fact, target string) int {
	t.Helper()
	rows, err := p.ShareLog("", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Event == event && r.FactID == fact && r.Target == target {
			n++
		}
	}
	return n
}

// A share into another account's project shows in the sharer's local
// log at once, and stays a single row once the sweep and the own-root
// pull bring down the server's copies of the same event.
func TestShareIntoAnotherAccountLogsLocallyOnce(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRW)

	w.bob.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mine, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "bob: the canary runs before the burst test",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "bob",
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()
	id := string(mine)

	pub := w.bob.publisher(t)
	if _, err := pub.Share([]string{id}, "alice/team"); err != nil {
		t.Fatalf("share: %v", err)
	}
	if n := logRows(t, pub, "share", id, "alice/team"); n != 1 {
		t.Fatalf("right after the share, bob's log has %d rows for it, want 1", n)
	}
	// The server recorded it in bob's own root too, from the wire share.
	srvRows, err := sharing.Publisher{DBPath: filepath.Join(w.serverRoot, "users", "bob", "db")}.ShareLog("", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(srvRows) != 1 || srvRows[0].FactID != id || srvRows[0].Target != "alice/team" || srvRows[0].Event != "share" {
		t.Fatalf("bob's server root log = %+v; want the one share into alice/team", srvRows)
	}

	w.bob.sweep(t)
	w.bob.syncAll(t)
	if n := logRows(t, w.bob.publisher(t), "share", id, "alice/team"); n != 1 {
		t.Fatalf("after sweep and pull, bob's log has %d rows for the share, want 1", n)
	}

	if _, err := w.bob.publisher(t).Unshare([]string{id}, "alice/team"); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	if n := logRows(t, w.bob.publisher(t), "unshare", id, "alice/team"); n != 1 {
		t.Fatalf("right after the unshare, bob's log has %d rows for it, want 1", n)
	}
	w.bob.syncAll(t)
	w.bob.sweep(t)
	if n := logRows(t, w.bob.publisher(t), "unshare", id, "alice/team"); n != 1 {
		t.Fatalf("after pull and sweep, bob's log has %d rows for the unshare, want 1", n)
	}
	// The own-root copy of the unshare is applied like any pulled
	// retraction, but bob's own fact is not a replica: it stays.
	if !w.bob.has(t, mine) {
		t.Fatal("the unshare event in bob's own root deleted the fact he authored")
	}
	if spaces := w.bob.spaces(t, mine); len(spaces) != 0 {
		t.Errorf("bob's fact is still placed in %v after the unshare", spaces)
	}
}
