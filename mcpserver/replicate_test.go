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
// agent-facing tools refuse shmem_ keys: a read queued on one machine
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
