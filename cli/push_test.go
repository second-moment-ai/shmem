package cli

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// `shmem push --all` exercises the bulk-upload path: load every
// local fact, compute dedup_keys, fan out batches to N workers, each
// on their own MCP session. These tests pin that contract via a
// stub MCP server.

type batchFact struct {
	ID        string            `json:"id,omitempty"`
	Content   string            `json:"content"`
	Source    string            `json:"source"`
	Project   string            `json:"project,omitempty"`
	DedupKey  string            `json:"dedup_key,omitempty"`
	Timestamp string            `json:"timestamp,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

type batchInput struct {
	Facts []batchFact `json:"facts"`
}

// batchRecording uses a mutex for allFacts because the stub server
// handler can fire concurrently when workers > 1 (each worker has
// its own MCP session, so the SDK doesn't serialize handler calls
// for us). atomic.Pointer would lose appends under the load-modify-
// store race.
type batchRecording struct {
	calls    *atomic.Int32
	lastCall *atomic.Pointer[batchInput]
	mu       stdsync.Mutex
	allFacts []batchFact
}

func (r *batchRecording) record(in batchInput) {
	r.mu.Lock()
	r.allFacts = append(r.allFacts, in.Facts...)
	r.mu.Unlock()
}

func (r *batchRecording) snapshot() []batchFact {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]batchFact, len(r.allFacts))
	copy(out, r.allFacts)
	return out
}

func stubBatchServer(t *testing.T) (*batchRecording, string) {
	t.Helper()
	rec := &batchRecording{
		calls:    &atomic.Int32{},
		lastCall: &atomic.Pointer[batchInput]{},
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory_batch"}, func(_ context.Context, _ *mcp.CallToolRequest, in batchInput) (*mcp.CallToolResult, any, error) {
		rec.calls.Add(1)
		rec.lastCall.Store(&in)
		rec.record(in)
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{
				"stored":  len(in.Facts),
				"deduped": 0,
				"skipped": 0,
				"failed":  0,
			},
			Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return rec, ts.URL
}

// seedLocal returns a populated local MemoryDB at a tempdir. Each
// seed fact gets a deliberately-old timestamp so the "preserves
// original timestamp" test can tell apart server-now from migrated.
func seedLocal(t *testing.T, n int) *db.MemoryDB {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	t.Setenv("SHMEM_CALLER_USER", "alice") // the seeded facts' author: this machine's own
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	base := time.Now().Add(-1 * time.Hour)
	for i := 0; i < n; i++ {
		_, err := memDB.Insert(
			"local fact "+string(rune('a'+i)),
			types.SourceUser,
			base.Add(-time.Duration(i)*time.Minute),
			map[string]string{
				"caller_user":  "alice",
				"caller_agent": "claude-code",
			},
		)
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	return memDB
}

// configureRemote points SHMEM_ROOT at a tempdir and adds a remote
// named "origin" with the stub-server URL. Returns the remote name
// so tests can pass it through.
func configureRemote(t *testing.T, url string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if err := remotes.Add("origin", url, "test-token"); err != nil {
		t.Fatalf("remotes.Add: %v", err)
	}
}

func TestPushAll_UploadsEveryFact(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	const seed = 10
	_ = seedLocal(t, seed)

	// batch=4 → ceil(10/4)=3 batches
	if err := runPushAll("", 4, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	if got := rec.calls.Load(); got != 3 {
		t.Errorf("expected 3 batches, got %d", got)
	}
	if got := len(rec.snapshot()); got != seed {
		t.Errorf("expected %d total facts uploaded, got %d", seed, got)
	}
}

// Every fact must carry a dedup_key. Without it the server can't
// dedup retries, and re-running push --all would produce duplicates.
func TestPushAll_EveryFactHasDedupKey(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	_ = seedLocal(t, 5)

	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	for i, f := range rec.snapshot() {
		if f.DedupKey == "" {
			t.Errorf("fact %d uploaded without dedup_key: %+v", i, f)
		}
	}
}

// Every fact keeps its local id on the server. A server-minted id
// leaves the two copies under different ids, which pull then keeps
// apart by dedup_key, so deletes and shares by id miss one side.
func TestPushAll_PreservesFactIDs(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 3)

	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	local, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, f := range local {
		want[string(f.ID)] = true
	}
	got := rec.snapshot()
	if len(got) != len(want) {
		t.Fatalf("uploaded %d facts, want %d", len(got), len(want))
	}
	for i, f := range got {
		if !want[f.ID] {
			t.Errorf("fact %d uploaded with id %q, not its local id", i, f.ID)
		}
	}
}

// A fact's metadata must reach the server, minus the fields the server
// stamps or the wire carries on its own.
func TestPushAll_SendsFactMetadata(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 0)
	if _, err := memDB.Insert("a note", types.SourceUser, time.Now().Add(-time.Hour),
		map[string]string{"caller_user": "alice", "kind": "note", "event": "standup", "fact_ids": "f1"}); err != nil {
		t.Fatal(err)
	}

	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	got := rec.snapshot()
	if len(got) != 1 {
		t.Fatalf("uploaded %d facts, want 1", len(got))
	}
	m := got[0].Metadata
	if m["kind"] != "note" || m["event"] != "standup" || m["fact_ids"] != "f1" {
		t.Errorf("metadata = %v, want kind, event and fact_ids", m)
	}
	if _, ok := m["caller_user"]; ok {
		t.Errorf("metadata carries caller_user: %v", m)
	}
}

// Original timestamps must be preserved end-to-end.
func TestPushAll_PreservesOriginalTimestamp(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	_ = seedLocal(t, 3)

	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	for i, f := range rec.snapshot() {
		if f.Timestamp == "" {
			t.Errorf("fact %d missing timestamp", i)
			continue
		}
		parsed, perr := time.Parse(time.RFC3339Nano, f.Timestamp)
		if perr != nil {
			t.Errorf("fact %d timestamp unparseable: %v", i, perr)
			continue
		}
		if time.Since(parsed) < time.Minute {
			t.Errorf("fact %d timestamp looks like server-now (%v)", i, parsed)
		}
	}
}

func TestPushAll_RequiresRemote(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	err := runPushAll("", 100, 1, nil)
	if err == nil {
		t.Fatal("expected error when no remote is configured")
	}
	if !strings.Contains(err.Error(), "shmem login") {
		t.Errorf("error should explain the missing remote: %v", err)
	}
}

// Caller fields must NOT be in the args (server stamps from auth).
// MCP schema validation enforces this — if the client sent them the
// stub server's batchFact struct would reject the call, so a green
// test confirms the contract.
func TestPushAll_DoesNotSendCallerFields(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	_ = seedLocal(t, 1)

	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	if len(rec.snapshot()) != 1 {
		t.Errorf("expected 1 fact uploaded, got %d", len(rec.snapshot()))
	}
}

// With workers>1, every fact still lands exactly once. Pins the
// parallel path: each batch goes to exactly one worker, no drops, no
// doubles.
func TestPushAll_ConcurrentWorkers_UploadsEveryFact(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	const seed = 50
	_ = seedLocal(t, seed)

	// batch=10 → 5 batches × 4 workers in parallel.
	if err := runPushAll("", 10, 4, nil); err != nil {
		t.Fatalf("push --all (parallel): %v", err)
	}
	if got := rec.calls.Load(); got != 5 {
		t.Errorf("expected 5 batch calls, got %d", got)
	}
	if got := len(rec.snapshot()); got != seed {
		t.Errorf("expected %d total facts, got %d", seed, got)
	}
}

// Explicit remote name resolves correctly (covers the `shmem push staging`
// invocation form).
func TestPushAll_NamedRemoteRouted(t *testing.T) {
	rec, url := stubBatchServer(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	// Add a default that should be ignored, plus the staging we'll target.
	if err := remotes.Add("origin", "https://unused.example.com/mcp", "tok"); err != nil {
		t.Fatalf("seed origin: %v", err)
	}
	if err := remotes.Add("staging", url, "tok"); err != nil {
		t.Fatalf("seed staging: %v", err)
	}
	_ = seedLocal(t, 3)

	if err := runPushAll("staging", 100, 1, nil); err != nil {
		t.Fatalf("push staging --all: %v", err)
	}
	if got := rec.calls.Load(); got != 1 {
		t.Errorf("expected 1 batch to staging stub, got %d", got)
	}
}

// runPushAll must return without panicking even when invoked many
// times in succession. The earlier double-close on progDone (worker
// goroutine via defer + caller after wg.Wait) raced under -race and
// could fire `panic: close of closed channel`. This pins the
// completion path: many sequential runs, all clean.
func TestPushAll_CompletionDoesNotDoubleCloseProgress(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	_ = seedLocal(t, 8)

	for i := 0; i < 25; i++ {
		if err := runPushAll("", 2, 4, nil); err != nil {
			t.Fatalf("iteration %d: push --all: %v", i, err)
		}
	}
	// Sanity: every iteration sent its 4 batches (8 facts / batch=2).
	if got := rec.calls.Load(); got != 25*4 {
		t.Errorf("expected %d batch calls, got %d", 25*4, got)
	}
}

func TestPushAll_UnknownRemoteRejected(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	_ = remotes.Add("origin", "https://x.example.com/mcp", "tok")

	err := runPushAll("nope", 100, 1, nil)
	if err == nil {
		t.Fatal("expected error for unknown remote")
	}
	if !strings.Contains(err.Error(), `"nope"`) {
		t.Errorf("error should name the unknown remote: %v", err)
	}
}

// A full upload sends only facts this root wrote: replicas (pulled or
// shared in) and a teammate's pre-via replica stay out of the pusher's
// account.
func TestPushAll_SkipsReplicasAndOthersFacts(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	t.Setenv("SHMEM_CALLER_USER", "alice")
	memDB := seedLocal(t, 2)
	for _, f := range []types.Fact{
		{Content: "pulled from alice's other machine", OwnerUser: "alice", Metadata: map[string]string{store.ViaKey: store.ViaPull}},
		{Content: "bob's shared fact", OwnerUser: "bob", Metadata: map[string]string{store.ViaKey: store.ViaSweep}},
		{Content: "bob's replica from before the via marker", OwnerUser: "bob", CallerUser: "bob"},
	} {
		f.ID, f.Source, f.Timestamp = types.NewFactID(), types.SourceUser, time.Now()
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}

	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	got := rec.snapshot()
	if len(got) != 2 {
		t.Fatalf("uploaded %d facts, want the 2 alice wrote here: %+v", len(got), got)
	}
	for _, f := range got {
		if !strings.HasPrefix(f.Content, "local fact") {
			t.Errorf("uploaded a fact this root did not write: %q", f.Content)
		}
	}
}

// A full upload takes this machine's share and unshare events to the
// account: one made before the first sign-in exists only here. An
// own-root delete event is left out, since the server writes those.
func TestPushAll_SendsShareEventsButNotDeletes(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 2)
	for _, meta := range []map[string]string{
		{"kind": "share-event", "event": "share", "project": "notes", "fact_ids": "f1"},
		{"kind": "share-event", "event": "delete", "fact_ids": string(types.NewFactID())},
	} {
		f := types.Fact{ID: types.NewFactID(), Content: "event", Source: types.SourceTool, Timestamp: time.Now(), OwnerUser: "alice", CallerUser: "alice", Metadata: meta}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := runPushAll("", 100, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	var shares, deletes int
	for _, f := range rec.snapshot() {
		switch f.Metadata["event"] {
		case "share":
			shares++
			if f.Metadata["kind"] != "share-event" || f.Metadata["fact_ids"] != "f1" {
				t.Errorf("share event uploaded without its metadata: %v", f.Metadata)
			}
		case "delete":
			deletes++
		}
	}
	if shares != 1 || deletes != 0 || len(rec.snapshot()) != 3 {
		t.Errorf("uploaded %d facts (%d share, %d delete events), want the 2 memories and the share event", len(rec.snapshot()), shares, deletes)
	}
}

// One fact with an unparseable timestamp doesn't stop a full upload:
// it is skipped and counted, and the rest go up.
func TestPushAll_SkipsUnreadableTimestamp(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 3)
	facts, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(os.Getenv("SHMEM_TREE_PATH"), "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE facts SET timestamp = 'garbage-ts' WHERE id = ?`, string(facts[0].ID)); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	st, err := pushAll("", 100, 1, pushAllOutput{})
	if err != nil {
		t.Fatalf("push --all: %v", err)
	}
	if got := len(rec.snapshot()); got != 2 || st.Unreadable != 1 {
		t.Errorf("uploaded %d facts, %d unreadable; want 2 uploaded, 1 skipped", got, st.Unreadable)
	}
}

// An upload of share events alone counts no memories: a batch is
// memories by which part it came from, not by starting at offset 0.
func TestPushAll_ShareEventsAloneCountNoMemories(t *testing.T) {
	rec, url := stubBatchServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 0)
	f := types.Fact{ID: types.NewFactID(), Content: "event", Source: types.SourceTool, Timestamp: time.Now(), OwnerUser: "alice", CallerUser: "alice",
		Metadata: map[string]string{"kind": "share-event", "event": "share", "project": "notes", "fact_ids": "f1"}}
	if _, err := memDB.InsertFact(f); err != nil {
		t.Fatal(err)
	}
	st, err := pushAll("", 100, 1, pushAllOutput{})
	if err != nil {
		t.Fatalf("push --all: %v", err)
	}
	if len(rec.snapshot()) != 1 || st.StoredMemories+st.DedupedMemories != 0 {
		t.Errorf("uploaded %d, counted %d stored + %d deduped memories; want the share event uploaded and no memories counted",
			len(rec.snapshot()), st.StoredMemories, st.DedupedMemories)
	}
}
