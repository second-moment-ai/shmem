package mcpserver

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// Sync carries the read label end to end over HTTP, now that the
// agent-facing tools refuse reserved keys: a read queued on one machine
// (the queue drain, one fact per call) and one uploaded in bulk (a first
// upload or shmem push --all) both reach the account's server labelled,
// and another machine pulls them back labelled. The client names itself
// as no older client did, so only the replication tools can take these
// pushes: add_memory and add_memory_batch would refuse them.
func TestSyncCarriesReadLabel(t *testing.T) {
	isolateProjectEnv(t)
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{
		"alice-token": {User: "alice", Root: filepath.Join(t.TempDir(), "alice")},
	})
	ctx := context.Background()
	alice, err := remotedb.New(ctx, remotedb.Config{URL: srv.URL + "/mcp", Token: "alice-token", ClientName: "sync-test"})
	if err != nil {
		t.Fatal(err)
	}
	defer alice.Close()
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
	state, err := sync.LoadState(filepath.Join(tmp, "sync"), "test")
	if err != nil {
		t.Fatal(err)
	}
	synced, err := sync.New(sync.Config{Local: local, Remote: alice, Queue: queue, State: state})
	if err != nil {
		t.Fatal(err)
	}

	queued := types.Fact{
		ID: types.NewFactID(), Content: "a queued read of the burst clamp", Source: types.SourceTool,
		Timestamp: time.Now(), Metadata: readfact.Label(map[string]string{readfact.KeyTool: "ask_memory"}),
	}
	if _, err := synced.InsertFact(queued); err != nil {
		t.Fatal(err)
	}
	if res, err := synced.FlushPending(ctx); err != nil || res.Failed > 0 {
		t.Fatalf("drain: %+v %v", res, err)
	}
	uploaded := types.Fact{
		ID: types.NewFactID(), Content: "an uploaded read of the burst clamp", Source: types.SourceTool,
		Timestamp: time.Now(), DedupKey: "k-upload", Metadata: readfact.Label(map[string]string{readfact.KeyTool: "shmem ask"}),
	}
	if res, err := alice.BatchInsert(ctx, []types.Fact{uploaded}); err != nil || res.Stored != 1 {
		t.Fatalf("batch insert: %+v %v", res, err)
	}

	pulled, _, err := alice.ListFactsSince(ctx, time.Unix(0, 0), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[types.FactID]types.Fact{}
	for _, f := range pulled {
		got[f.ID] = f
	}
	for _, want := range []types.Fact{queued, uploaded} {
		f, ok := got[want.ID]
		if !ok {
			t.Errorf("%q did not reach the server", want.Content)
			continue
		}
		if !readfact.IsRead(f.Metadata) || f.Metadata[readfact.KeyTool] != want.Metadata[readfact.KeyTool] {
			t.Errorf("%q pulled back with metadata %v, want the read label and tool", want.Content, f.Metadata)
		}
	}
}

// replicate_memory writes into another account's project, through a
// write grant on it, as add_memory does: keeping only metadata that may
// cross accounts. A teammate who calls it with shmem's reserved keys (a
// read label among them) leaves none in the owner's root; the fact and
// its travelling kind land. So does add_membership's fact payload, which
// a hosted server takes with its reserved keys. replicate_memory_batch, like add_memory_batch,
// writes only into the caller's own root: an entry naming the owner's
// project stays in the teammate's, so nothing of it reaches the owner.
func TestCrossUserSyncWritesOverHTTPKeepNoShmemKeys(t *testing.T) {
	alice, bob, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "rw"})

	meta := map[string]any{"shmem_kind": "read", "shmem_read_tool": "ask_memory", "capture": "hook", "session_id": "s1", "kind": "note"}
	single, batched, member := types.NewFactID(), types.NewFactID(), types.NewFactID()
	call(t, bob, "replicate_memory", map[string]any{
		"id": string(single), "content": "bob's replicated note", "source": "user",
		"project": "alice/team", "dedup_key": "k1", "metadata": meta,
	})
	call(t, bob, "replicate_memory_batch", map[string]any{"facts": []map[string]any{{
		"id": string(batched), "content": "bob's replicated batch note", "source": "user",
		"project": "alice/team", "dedup_key": "k2", "metadata": meta,
	}}})
	// Not a read's label here: reads are never shared, so add_membership
	// refuses one before the metadata filter is reached.
	call(t, bob, "add_membership", map[string]any{
		"fact_id": string(member), "project": "alice/team",
		"fact": map[string]any{"content": "bob's shared note", "source": "tool", "caller_user": "bob",
			"metadata": map[string]any{"shmem_kind": "anything", "shmem_read_tool": "ask_memory", "kind": "note"}},
	})

	ctx := context.Background()
	inRoot := func(conn *remotedb.RemoteMemoryDB) map[types.FactID]types.Fact {
		facts, _, err := conn.ListFactsSince(ctx, time.Unix(0, 0), 0, "")
		if err != nil {
			t.Fatal(err)
		}
		got := map[types.FactID]types.Fact{}
		for _, f := range facts {
			got[f.ID] = f
		}
		return got
	}
	alices := inRoot(alice)
	for _, id := range []types.FactID{single, member} {
		f, ok := alices[id]
		if !ok {
			t.Errorf("bob's write %s did not land in alice's root", id)
			continue
		}
		for _, k := range []string{"shmem_kind", "shmem_read_tool", "capture", "session_id"} {
			if _, ok := f.Metadata[k]; ok {
				t.Errorf("%q landed in alice's root with %s: %v", f.Content, k, f.Metadata)
			}
		}
		if f.Metadata["kind"] != "note" {
			t.Errorf("%q lost its travelling kind: %v", f.Content, f.Metadata)
		}
	}
	if _, ok := alices[batched]; ok {
		t.Error("bob's replicate_memory_batch entry reached alice's root")
	}
	if _, ok := inRoot(bob)[batched]; !ok {
		t.Error("bob's replicate_memory_batch entry is not in his own root")
	}
}
