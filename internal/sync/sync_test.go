package sync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/types"
)

// End-to-end orchestrator tests: real local SQLite MemoryDB, a real
// pending queue, a real remotedb client pointed at an httptest-backed
// MCP server. The server is a hand-rolled stub that records add_memory
// calls and serves list_facts_since with canned responses, so each test
// can assert on both directions of the wire.

// stubMCP records add_memory inputs and tracks whether the server
// should respond successfully or fail. failNext flips behavior so
// tests can simulate offline → online transitions without bouncing
// the httptest server.
type stubMCP struct {
	addCalls  atomic.Int32
	lastAdd   atomic.Pointer[addArgs]
	failNext  atomic.Bool
	pullFacts []types.Fact // returned from list_facts_since
	whoamiErr string       // whoami fails with this; "" answers as a server without whoami
}

type addArgs struct {
	Content     string            `json:"content"`
	Source      string            `json:"source"`
	CallerUser  string            `json:"caller_user,omitempty"`
	CallerAgent string            `json:"caller_agent,omitempty"`
	Project     string            `json:"project,omitempty"`
	DedupKey    string            `json:"dedup_key,omitempty"`
	Timestamp   string            `json:"timestamp,omitempty"`
	ID          string            `json:"id,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type listInput struct {
	Since   string `json:"since"`
	Limit   int    `json:"limit,omitempty"`
	Project string `json:"project,omitempty"`
}

func newStub(t *testing.T) (*stubMCP, *httptest.Server) {
	t.Helper()
	stub := &stubMCP{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)

	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, args addArgs) (*mcp.CallToolResult, any, error) {
		if stub.failNext.Load() {
			return &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: "simulated server failure"}},
			}, nil, nil
		}
		stub.addCalls.Add(1)
		stub.lastAdd.Store(&args)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "Memory stored (id=00000000-0000-0000-0000-000000000001)"}},
		}, nil, nil
	})

	mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		if stub.whoamiErr != "" {
			return nil, nil, errors.New(stub.whoamiErr)
		}
		return nil, nil, errors.New("unknown tool \"whoami\"")
	})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(_ context.Context, _ *mcp.CallToolRequest, _ listInput) (*mcp.CallToolResult, any, error) {
		factsOut := make([]map[string]any, 0, len(stub.pullFacts))
		for _, f := range stub.pullFacts {
			out := map[string]any{
				"id":        string(f.ID),
				"content":   f.Content,
				"source":    string(f.Source),
				"timestamp": f.Timestamp.Format(time.RFC3339Nano),
				"dedup_key": f.DedupKey,
			}
			if f.CallerUser != "" {
				out["caller_user"] = f.CallerUser
			}
			if len(f.Metadata) > 0 {
				out["metadata"] = f.Metadata
			}
			factsOut = append(factsOut, out)
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{
				"facts":    factsOut,
				"has_more": false,
			},
			Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return stub, ts
}

// newOrchestrator stands up local DB + pending queue + remote client
// + state, returns a wired SyncedMemoryDB ready for testing.
func newOrchestrator(t *testing.T, remoteURL string) (*SyncedMemoryDB, *stubMCP, *db.MemoryDB) {
	t.Helper()
	tmp := t.TempDir()

	local, err := db.Open(filepath.Join(tmp, "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("local DB open: %v", err)
	}
	t.Cleanup(func() { _ = local.Close() })

	queue, err := pending.Open(filepath.Join(tmp, "pending"))
	if err != nil {
		t.Fatalf("queue open: %v", err)
	}
	t.Cleanup(func() { _ = queue.Close() })

	remote, err := remotedb.New(context.Background(), remotedb.Config{URL: remoteURL, Token: "x"})
	if err != nil {
		t.Fatalf("remote new: %v", err)
	}
	t.Cleanup(func() { _ = remote.Close() })

	state, err := LoadState(filepath.Join(tmp, "sync"), remoteURL)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}

	s, err := New(Config{Local: local, Remote: remote, Queue: queue, State: state})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, nil, local
}

// Happy path: Insert writes locally AND sends to the remote in one
// pass. After Insert the pending queue is empty and the server has
// received the add_memory call.
func TestInsert_LocalPlusRemote(t *testing.T) {
	stub, ts := newStub(t)
	s, _, local := newOrchestrator(t, ts.URL)

	_, err := s.Insert("hello", types.SourceUser, time.Now(), map[string]string{
		"caller_user": "tester",
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}

	stats, _ := local.Stats()
	if stats.FactCount != 1 {
		t.Errorf("local FactCount = %d, want 1", stats.FactCount)
	}
	qs, _ := s.queue.Stats()
	if qs.Pending != 0 {
		t.Errorf("pending queue should be empty after successful push, got Pending=%d, LastError=%q", qs.Pending, qs.LastError)
	}
	if stub.addCalls.Load() != 1 {
		t.Errorf("server saw %d add_memory calls, want 1", stub.addCalls.Load())
	}
	got := stub.lastAdd.Load()
	if got == nil || got.DedupKey == "" {
		t.Errorf("server didn't receive a dedup_key: %+v", got)
	}
}

// Offline-then-online: server fails the first Insert; fact stays in
// pending. After we flip the stub to success and call FlushPending,
// the queue drains and the server sees the call.
func TestInsert_OfflineQueuedThenDrains(t *testing.T) {
	stub, ts := newStub(t)
	stub.failNext.Store(true) // server simulates being down

	s, _, local := newOrchestrator(t, ts.URL)

	// Insert while "offline" — local succeeds, push fails, fact in queue.
	_, err := s.Insert("offline fact", types.SourceUser, time.Now(), map[string]string{
		"caller_user": "tester",
	})
	if err != nil {
		t.Fatalf("Insert (offline): %v", err)
	}
	stats, _ := local.Stats()
	if stats.FactCount != 1 {
		t.Errorf("local should have the fact even when remote is down, got FactCount=%d", stats.FactCount)
	}
	qs, _ := s.queue.Stats()
	if qs.Pending != 1 {
		t.Errorf("pending queue should hold the fact, got Pending=%d", qs.Pending)
	}

	// "Come back online": stop failing, drain the queue.
	stub.failNext.Store(false)
	res, err := s.FlushPending(context.Background())
	if err != nil {
		t.Fatalf("FlushPending: %v", err)
	}
	if res.Sent != 1 {
		t.Errorf("FlushPending Sent = %d, want 1", res.Sent)
	}

	qs2, _ := s.queue.Stats()
	if qs2.Pending != 0 {
		t.Errorf("pending queue should be empty after successful drain, got Pending=%d", qs2.Pending)
	}
	if stub.addCalls.Load() == 0 {
		t.Errorf("server saw 0 add_memory calls; expected at least 1 after drain")
	}
}

// PullThenRead: server has new facts; client imports them into local
// DB and bumps the sync cursor. Calling PullThenRead a second time
// is a no-op because dedup_key matches.
func TestPullThenRead_ImportsRemoteFacts(t *testing.T) {
	stub, ts := newStub(t)
	stub.pullFacts = []types.Fact{
		{
			ID: "remote-1", Content: "from another machine",
			Source: types.SourceLLM, Timestamp: time.Now().Add(-time.Hour),
			DedupKey: "remote-dedup-1",
		},
	}

	s, _, local := newOrchestrator(t, ts.URL)

	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatalf("PullThenRead: %v", err)
	}

	stats, _ := local.Stats()
	if stats.FactCount != 1 {
		t.Errorf("after pull, local FactCount = %d, want 1", stats.FactCount)
	}

	// State cursor advanced. The stub predates the arrival cursor (it
	// rejects after_seq), so the pull pages by timestamp.
	if s.state.LastSync.IsZero() {
		t.Errorf("LastSync should be advanced after a successful pull")
	}
	if s.state.PullSeq != nil {
		t.Errorf("PullSeq = %d against a server without arrival paging, want unset", *s.state.PullSeq)
	}
	if time.Since(s.state.PulledAt) > time.Minute {
		t.Errorf("PulledAt = %v, want the time the pull finished", s.state.PulledAt)
	}

	// Second pull is a no-op: dedup_key matches, fact already local.
	prev := s.state.LastSync
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatalf("second PullThenRead: %v", err)
	}
	stats2, _ := local.Stats()
	if stats2.FactCount != 1 {
		t.Errorf("second pull should be a no-op, got FactCount=%d", stats2.FactCount)
	}
	if s.state.LastSync.Before(prev) {
		t.Errorf("LastSync regressed: %v < %v", s.state.LastSync, prev)
	}
}

// Dedup key is deterministic: same content + same caller + same timestamp
// always yields the same key. That's load-bearing for queue retries
// and for the local-fact-already-present skip in PullThenRead.
func TestComputeDedupKey_Stable(t *testing.T) {
	ts := time.Date(2026, 5, 18, 12, 0, 0, 0, time.UTC)
	k1 := ComputeDedupKey("hello", "alice", ts)
	k2 := ComputeDedupKey("hello", "alice", ts)
	if k1 != k2 {
		t.Errorf("deterministic: %q != %q", k1, k2)
	}

	// Different content → different key.
	if ComputeDedupKey("hi", "alice", ts) == k1 {
		t.Errorf("different content should produce different key")
	}
	// Different caller → different key.
	if ComputeDedupKey("hello", "other", ts) == k1 {
		t.Errorf("different caller should produce different key")
	}
}

// State persistence: save + reload round-trips LastSync correctly.
// Lost state file falls through to a fresh State, which is the
// "30d catch-up" path documented on PullThenRead.
func TestState_PersistsAcrossLoads(t *testing.T) {
	dir := t.TempDir()
	s1, err := LoadState(dir, "http://example/mcp")
	if err != nil {
		t.Fatalf("LoadState #1: %v", err)
	}
	want := time.Date(2026, 5, 18, 10, 0, 0, 0, time.UTC)
	s1.LastSync = want
	if err := s1.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	s2, err := LoadState(dir, "http://example/mcp")
	if err != nil {
		t.Fatalf("LoadState #2: %v", err)
	}
	if !s2.LastSync.Equal(want) {
		t.Errorf("LastSync = %v, want %v", s2.LastSync, want)
	}
}

// Different RemoteURL on reload means we're talking to a different
// server — don't carry the cursor across, that'd silently miss data
// on the new server.
func TestState_DifferentURLResetsCursor(t *testing.T) {
	dir := t.TempDir()
	s1, _ := LoadState(dir, "http://server-a/mcp")
	s1.LastSync = time.Now()
	_ = s1.Save()

	s2, err := LoadState(dir, "http://server-b/mcp")
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !s2.LastSync.IsZero() {
		t.Errorf("cursor should reset on server change, got %v", s2.LastSync)
	}
}

// InsertFact must stamp owner_user from the cached account identity so
// owner filters don't drift from the account between backfills. An
// explicit OwnerUser on the fact wins; no account preserves the store's
// writer-is-owner fallback.
func TestInsertFact_StampsOwnerFromAccount(t *testing.T) {
	stub, ts := newStub(t)
	_ = stub
	s, _, local := newOrchestrator(t, ts.URL)
	s.account = "alice"

	id, err := s.InsertFact(types.Fact{Content: "stamped", Source: types.SourceUser, CallerUser: "alice@laptop"})
	if err != nil {
		t.Fatalf("InsertFact: %v", err)
	}
	got, err := local.Store.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OwnerUser != "alice" {
		t.Errorf("owner_user = %q, want account %q", got.OwnerUser, "alice")
	}
	if got.CallerUser != "alice@laptop" {
		t.Errorf("caller_user = %q, want the device stamp preserved", got.CallerUser)
	}

	id2, err := s.InsertFact(types.Fact{Content: "explicit", Source: types.SourceUser, OwnerUser: "someone-else"})
	if err != nil {
		t.Fatalf("InsertFact explicit: %v", err)
	}
	got2, _ := local.Store.Get(id2)
	if got2.OwnerUser != "someone-else" {
		t.Errorf("explicit owner_user = %q, want preserved", got2.OwnerUser)
	}
}

// State round-trips the cached account, and a remote-URL change drops
// it along with the cursor — an account is meaningless across servers.
func TestState_PersistsAccount(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadState(dir, "https://a.example")
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	st.Account = "alice"
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	again, err := LoadState(dir, "https://a.example")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if again.Account != "alice" {
		t.Errorf("Account = %q after reload, want %q", again.Account, "alice")
	}

	other, err := LoadState(dir, "https://b.example")
	if err != nil {
		t.Fatalf("reload other URL: %v", err)
	}
	if other.Account != "" {
		t.Errorf("Account = %q for a different remote, want dropped", other.Account)
	}
}

// A walk restarted from the beginning is floored at the newest fact
// seen, but never past this machine's clock: one future-dated fact must
// not put every correctly dated fact below the floor.
func TestWalkFloor_CappedAtNow(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	if got := walkFloor(past); !got.Equal(past.Add(-time.Second)) {
		t.Errorf("walkFloor(past) = %v, want a second before it", got)
	}
	if got := walkFloor(time.Now().Add(time.Hour)); got.After(time.Now()) {
		t.Errorf("walkFloor(future) = %v, want no later than now", got)
	}
}
