package sync

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Unpushed + QueueFacts queue exactly the facts this root wrote that never
// entered the queue — never a replica or another user's fact — and a
// second run queues nothing.
func TestUnpushedQueue(t *testing.T) {
	tmp := t.TempDir()
	local, err := db.Open(filepath.Join(tmp, "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	queue, err := pending.Open(filepath.Join(tmp, "pending"))
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()
	state, err := LoadState(filepath.Join(tmp, "sync"), "http://remote")
	if err != nil {
		t.Fatal(err)
	}
	const account, stamp = "dan@secondmoment.ai", "dan@laptop"
	s, err := New(Config{Local: local, Queue: queue, State: state, Account: account})
	if err != nil {
		t.Fatal(err)
	}

	ts := time.Now().Add(-time.Hour)
	insert := func(content, owner string, meta map[string]string) types.FactID {
		t.Helper()
		id, err := local.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: content, Source: types.SourceUser, Timestamp: ts,
			CallerUser: stamp, CallerAgent: "claude-code", OwnerUser: owner, Project: "shmem", Metadata: meta,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	stranded := insert("stranded by the local MCP", stamp, map[string]string{"kind": "note"})
	strandedAcct := insert("stranded, owner already canonical", account, nil)
	insert("pulled from my other machine", account, map[string]string{store.ViaKey: store.ViaPull})
	insert("a teammate's shared fact", "bob@secondmoment.ai", map[string]string{store.ViaKey: store.ViaSweep})
	insert("a teammate's replica from before the via marker", "bob@secondmoment.ai", nil)
	if _, err := s.InsertFact(types.Fact{Content: "already queued", CallerUser: stamp, Timestamp: ts}); err != nil {
		t.Fatal(err)
	}

	before, _ := queue.Stats()
	n, err := queueUnpushed(t, s, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("queued %d facts, want 2 (the two stranded own facts)", n)
	}

	var got []types.Fact
	if _, err := queue.Drain(t.Context(), func(_ context.Context, f types.Fact) error {
		got = append(got, f)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != before.Pending+2 {
		t.Fatalf("queue held %d facts, want %d", len(got), before.Pending+2)
	}
	byID := map[string]types.Fact{}
	for _, f := range got {
		byID[f.Metadata["id"]] = f
	}
	for _, id := range []types.FactID{stranded, strandedAcct} {
		f, ok := byID[string(id)]
		if !ok {
			t.Fatalf("stranded fact %s was not queued under its own id", id)
		}
		if f.DedupKey == "" || f.Metadata["dedup_key"] != f.DedupKey {
			t.Errorf("queued %s without a dedup key: %+v", id, f)
		}
		if f.Metadata["caller_user"] != stamp || f.Metadata["project"] != "shmem" {
			t.Errorf("queued %s lost its author or project: %v", id, f.Metadata)
		}
	}
	if byID[string(stranded)].Metadata["kind"] != "note" {
		t.Errorf("queued fact lost its metadata: %v", byID[string(stranded)].Metadata)
	}

	// Drained outside FlushPending, nothing marked them pushed locally;
	// the queue and server fold the repeat by dedup key and id.
	n, err = queueUnpushed(t, s, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("re-run after drain queued %d, want the same 2 (the server dedups them)", n)
	}
	if n, _ = queueUnpushed(t, s, stamp); n != 0 {
		t.Errorf("re-run with the facts still queued queued %d more, want 0", n)
	}
	// Facts sitting in the queue aren't stranded: a re-run lists none.
	if facts, _, err := s.Unpushed(stamp); err != nil || len(facts) != 0 {
		t.Errorf("re-run with the facts still queued lists %d as stranded (err %v), want 0", len(facts), err)
	}
}

// An unkeyed fact whose computed dedup key another local row already
// holds (the copy an own-root pull brought back) is synced, not
// stranded; an unkeyed fact with no such twin still qualifies.
func TestUnpushedSkipsKeyedTwin(t *testing.T) {
	tmp := t.TempDir()
	local, err := db.Open(filepath.Join(tmp, "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	queue, err := pending.Open(filepath.Join(tmp, "pending"))
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()
	state, err := LoadState(filepath.Join(tmp, "sync"), "http://remote")
	if err != nil {
		t.Fatal(err)
	}
	const stamp = "alice@laptop"
	s, err := New(Config{Local: local, Queue: queue, State: state, Account: "alice@example.com"})
	if err != nil {
		t.Fatal(err)
	}

	ts := time.Now().Add(-time.Hour)
	insert := func(f types.Fact) types.FactID {
		t.Helper()
		f.ID, f.Source, f.CallerUser, f.OwnerUser = types.NewFactID(), types.SourceUser, stamp, stamp
		id, err := local.InsertFact(f)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	original := insert(types.Fact{Content: "pushed, then pulled back", Timestamp: ts})
	stored, err := local.Store.Get(original)
	if err != nil {
		t.Fatal(err)
	}
	insert(types.Fact{
		Content: stored.Content, Timestamp: stored.Timestamp,
		DedupKey: ComputeDedupKey(stored.Content, stored.CallerUser, stored.Timestamp),
		Metadata: map[string]string{store.ViaKey: store.ViaPull},
	})
	stranded := insert(types.Fact{Content: "never left this machine", Timestamp: ts})

	got, _, err := s.Unpushed(stamp)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != stranded {
		t.Fatalf("Unpushed = %v, want only the stranded fact %s", got, stranded)
	}
}

func TestOwnFact(t *testing.T) {
	const account, stamp = "dan@secondmoment.ai", "dan@laptop"
	cases := []struct {
		name  string
		f     types.Fact
		known bool // result with account and stamp known
		blind bool // result with neither known
	}{
		{"own, stamped", types.Fact{OwnerUser: stamp}, true, false},
		{"own, account", types.Fact{OwnerUser: account}, true, false},
		{"unowned", types.Fact{}, true, true},
		{"replica", types.Fact{OwnerUser: account, Metadata: map[string]string{store.ViaKey: store.ViaPull}}, false, false},
		{"pre-via teammate replica", types.Fact{OwnerUser: "bob"}, false, false},
	}
	for _, c := range cases {
		if got := OwnFact(c.f, account, stamp); got != c.known {
			t.Errorf("%s: OwnFact = %v, want %v", c.name, got, c.known)
		}
		if got := OwnFact(c.f, "", ""); got != c.blind {
			t.Errorf("%s with no identity: OwnFact = %v, want %v", c.name, got, c.blind)
		}
	}
}

// queueUnpushed is the --stranded sequence: select, then queue.
func queueUnpushed(t *testing.T, s *SyncedMemoryDB, stamp string) (int, error) {
	t.Helper()
	facts, _, err := s.Unpushed(stamp)
	if err != nil {
		return 0, err
	}
	return s.QueueFacts(facts)
}

// A fact whose stored timestamp can't be parsed is skipped and counted
// rather than failing the whole listing: the rest still qualify.
func TestUnpushedSkipsUnreadableTimestamp(t *testing.T) {
	tmp := t.TempDir()
	local, err := db.Open(filepath.Join(tmp, "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	queue, err := pending.Open(filepath.Join(tmp, "pending"))
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()
	state, err := LoadState(filepath.Join(tmp, "sync"), "http://remote")
	if err != nil {
		t.Fatal(err)
	}
	const stamp = "alice@laptop"
	s, err := New(Config{Local: local, Queue: queue, State: state, Account: "alice@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []types.FactID
	for _, c := range []string{"readable", "garbled"} {
		id, err := local.InsertFact(types.Fact{ID: types.NewFactID(), Content: c, Source: types.SourceUser,
			Timestamp: time.Now().Add(-time.Hour), CallerUser: stamp, OwnerUser: stamp})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	raw, err := sql.Open("sqlite", filepath.Join(tmp, "local", "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE facts SET timestamp = 'garbage-ts' WHERE id = ?`, string(ids[1])); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	got, unreadable, err := s.Unpushed(stamp)
	if err != nil {
		t.Fatalf("Unpushed: %v", err)
	}
	if len(got) != 1 || got[0].ID != ids[0] || unreadable != 1 {
		t.Errorf("Unpushed = %v, %d unreadable; want only %s, 1 unreadable", got, unreadable, ids[0])
	}
}
