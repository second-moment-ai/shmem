package sync

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// deleteEvent is an own-root delete event as the server writes it.
func deleteEvent(actor string, ids ...types.FactID) types.Fact {
	var s []string
	for _, id := range ids {
		s = append(s, string(id))
	}
	return types.Fact{
		ID: types.NewFactID(), Content: "[share-event] delete", Source: types.SourceTool,
		Timestamp: time.Now(), CallerUser: actor, OwnerUser: actor,
		Metadata: map[string]string{"kind": "share-event", "event": DeleteEvent, "fact_ids": strings.Join(s, ","), "actor": actor},
	}
}

func newDeleteWorld(t *testing.T) (*db.MemoryDB, *pending.Queue) {
	t.Helper()
	tmp := t.TempDir()
	local, err := db.Open(filepath.Join(tmp, "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = local.Close() })
	q, err := pending.Open(filepath.Join(tmp, "pending"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return local, q
}

func addLocal(t *testing.T, memDB *db.MemoryDB, content string, meta map[string]string) types.FactID {
	t.Helper()
	id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "alice", Metadata: meta})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func present(memDB *db.MemoryDB, id types.FactID) bool {
	f, err := memDB.Store.Get(id)
	return err == nil && f != nil
}

// A delete event removes every local copy it names, pulled or authored
// here, and nothing else.
func TestApplyDeleteEvents_DeletesNamedCopies(t *testing.T) {
	local, q := newDeleteWorld(t)
	pulled := addLocal(t, local, "pulled from the root", map[string]string{store.ViaKey: store.ViaPull})
	authored := addLocal(t, local, "written on this machine, deleted on another", nil)
	kept := addLocal(t, local, "not named", nil)

	n, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", pulled, authored, types.NewFactID())})
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("deleted %d, want 2", n)
	}
	if present(local, pulled) || present(local, authored) {
		t.Error("a named copy survived its delete event")
	}
	if !present(local, kept) {
		t.Error("a fact the event does not name was deleted")
	}
	if n, _ := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", pulled, authored)}); n != 0 {
		t.Errorf("replayed event deleted %d, want 0", n)
	}
}

// A deleted fact's queued push is withdrawn, so a later drain cannot
// restore it on the server.
func TestApplyDeleteEvents_WithdrawsQueuedPush(t *testing.T) {
	local, q := newDeleteWorld(t)
	id := addLocal(t, local, "queued here, deleted elsewhere", nil)
	if _, err := q.Append(types.Fact{Content: "queued here, deleted elsewhere", Source: types.SourceUser,
		Timestamp: time.Now(), DedupKey: "k1", Metadata: map[string]string{"id": string(id)}}); err != nil {
		t.Fatal(err)
	}

	if _, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", id)}); err != nil {
		t.Fatal(err)
	}
	if st, _ := q.Stats(); st.Pending != 0 {
		t.Errorf("queue still holds %d push(es) for the deleted fact", st.Pending)
	}
	if present(local, id) {
		t.Error("the fact survived its delete event")
	}
}

// Events another account wrote into the root, or that arrived in it as
// replicas, delete nothing; neither do other share-events.
func TestApplyDeleteEvents_IgnoresUntrustedEvents(t *testing.T) {
	local, q := newDeleteWorld(t)
	id := addLocal(t, local, "alice's fact", nil)

	replica := deleteEvent("alice", id)
	replica.Metadata[store.ViaKey] = store.ViaWire
	unshare := deleteEvent("alice", id)
	unshare.Metadata["event"] = "unshare"
	for name, ev := range map[string]types.Fact{
		"another account": deleteEvent("mallory", id),
		"replica":         replica,
		"unshare":         unshare,
	} {
		if n, _ := ApplyDeleteEvents(local, q, "alice", []types.Fact{ev}); n != 0 || !present(local, id) {
			t.Errorf("%s: deleted %d, want the fact kept", name, n)
		}
	}
	// A remote that names no account authenticates nobody: every writer
	// is the owner.
	if n, _ := ApplyDeleteEvents(local, q, "", []types.Fact{deleteEvent("alice@laptop", id)}); n != 1 {
		t.Errorf("unauthenticated remote: deleted %d, want 1", n)
	}
}

// A copy a foreign space also holds is that space's to drop.
func TestApplyDeleteEvents_KeepsForeignSpaceCopy(t *testing.T) {
	local, q := newDeleteWorld(t)
	id := addLocal(t, local, "also in bob's space", map[string]string{store.ViaKey: store.ViaSweep})
	if _, err := local.Store.AddMembership(id, "bob/team", "bob", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, _ := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", id)}); n != 0 || !present(local, id) {
		t.Errorf("deleted %d; a foreign space's copy should be left to its sweep", n)
	}
}

// The own-root pull applies a delete event in the stream and does not
// store the event itself.
func TestPullThenRead_AppliesDeleteEvents(t *testing.T) {
	stub, ts := newStub(t)
	s, _, local := newOrchestrator(t, ts.URL)
	gone := types.Fact{ID: types.NewFactID(), Content: "deleted on another machine", Source: types.SourceUser,
		Timestamp: time.Now().Add(-time.Hour)}
	stub.pullFacts = []types.Fact{gone}
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !present(local, gone.ID) {
		t.Fatal("setup: the first pull did not import the fact")
	}

	ev := deleteEvent("alice", gone.ID)
	stub.pullFacts = []types.Fact{ev}
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	if present(local, gone.ID) {
		t.Error("the pulled copy survived a delete event in the own-root stream")
	}
	if present(local, ev.ID) {
		t.Error("the delete event was stored as a fact")
	}
}

// A failed account lookup is not a remote that names no account: the
// events go unapplied and are not passed over.
func TestDeleteEventAccount(t *testing.T) {
	for _, c := range []struct {
		name, account, cached string
		err                   error
		want                  string
		ok                    bool
	}{
		{"named", "alice", "", nil, "alice", true},
		{"cached on failure", "", "alice", errors.New("timeout"), "alice", true},
		{"no whoami", "", "", remotedb.ErrWhoamiUnsupported, "", true},
		{"unauthenticated", "", "", remotedb.ErrNoAccount, "", true},
		{"lookup failed", "", "", errors.New("timeout"), "", false},
	} {
		got, ok := DeleteEventAccount(c.account, c.err, c.cached)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

// When the account cannot be looked up, the own-root pull applies no
// delete event and keeps its cursor before it, so a later pull retries.
func TestPullThenRead_KeepsDeleteEventWhenAccountUnknown(t *testing.T) {
	stub, ts := newStub(t)
	s, _, local := newOrchestrator(t, ts.URL)
	gone := types.Fact{ID: types.NewFactID(), Content: "deleted on another machine", Source: types.SourceUser,
		Timestamp: time.Now().Add(-time.Hour)}
	stub.pullFacts = []types.Fact{gone}
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}

	stub.whoamiErr = "transient failure"
	ev := deleteEvent("mallory", gone.ID)
	stub.pullFacts = []types.Fact{ev}
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !present(local, gone.ID) {
		t.Error("a delete event was applied without knowing the account")
	}
	s.mu.Lock()
	cursor := s.state.LastSync
	s.mu.Unlock()
	if !cursor.Before(ev.Timestamp) {
		t.Errorf("cursor %v moved past the unapplied delete event at %v", cursor, ev.Timestamp)
	}
}
