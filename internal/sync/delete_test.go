package sync

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	gosync "sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/types"
)

// holdingStub is a remote that keeps the ids it holds: add_memory adds,
// delete_memory removes (an unknown id is no error, like the real
// server). onAdd, when set, runs before an add lands.
type holdingStub struct {
	mu    gosync.Mutex
	held  map[string]bool
	adds  int
	fail  bool
	onAdd func(id string)
}

func (h *holdingStub) holds() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for id := range h.held {
		out = append(out, id)
	}
	return out
}

func newHoldingStub(t *testing.T) (*holdingStub, *httptest.Server) {
	t.Helper()
	h := &holdingStub{held: map[string]bool{}}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, args addArgs) (*mcp.CallToolResult, any, error) {
		h.mu.Lock()
		fail, onAdd := h.fail, h.onAdd
		h.mu.Unlock()
		if fail {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "down"}}}, nil, nil
		}
		if onAdd != nil {
			onAdd(args.ID)
		}
		h.mu.Lock()
		h.held[args.ID] = true
		h.adds++
		h.mu.Unlock()
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Memory stored (id=" + args.ID + ")"}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "delete_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, args struct {
		FactIDs []string `json:"fact_ids"`
	}) (*mcp.CallToolResult, any, error) {
		h.mu.Lock()
		for _, id := range args.FactIDs {
			delete(h.held, id)
		}
		h.mu.Unlock()
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return h, ts
}

// Facts deleted while still queued (the remote was down) never reach
// the remote on a later drain — batch delete, one of them queued twice.
func TestDeleteMany_WithdrawsQueuedFacts(t *testing.T) {
	h, ts := newHoldingStub(t)
	h.fail = true
	s, _, _ := newOrchestrator(t, ts.URL)

	var ids []types.FactID
	for _, c := range []string{"one", "two", "kept"} {
		id, err := s.InsertFact(types.Fact{Content: c, Source: types.SourceUser, CallerUser: "tester"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// The same fact queued a second time under another key.
	dup := types.Fact{Content: "one again", Source: types.SourceUser, Timestamp: time.Now(),
		DedupKey: "dup-key", Metadata: map[string]string{"id": string(ids[0])}}
	if _, err := s.queue.Append(dup); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.DeleteMany(ids[:2])
	if err != nil || len(deleted) != 2 {
		t.Fatalf("DeleteMany = %v, %v", deleted, err)
	}
	h.mu.Lock()
	h.fail = false
	h.mu.Unlock()
	res, err := s.FlushPending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := h.holds(); len(got) != 1 || got[0] != string(ids[2]) || res.Sent != 1 {
		t.Errorf("remote holds %v after drain (result %+v), want only the kept fact", got, res)
	}
}

// A delete landing while the drain's send of the same fact is in flight
// leaves no copy on the remote, whichever of the two finishes first.
func TestDelete_RacingDrainLeavesNothing(t *testing.T) {
	h, ts := newHoldingStub(t)
	h.fail = true
	s, _, _ := newOrchestrator(t, ts.URL)
	id, err := s.InsertFact(types.Fact{Content: "racy", Source: types.SourceUser, CallerUser: "tester"})
	if err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	h.fail = false
	// The delete runs, remote delete included, before the add lands:
	// the worst ordering for the delete's own server call.
	h.onAdd = func(string) {
		if ok, err := s.Delete(id); err != nil || !ok {
			t.Errorf("Delete = %v, %v", ok, err)
		}
	}
	h.mu.Unlock()
	res, err := s.FlushPending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := h.holds(); len(got) != 0 {
		t.Errorf("remote holds %v, want nothing (result %+v)", got, res)
	}
	if res.Withdrawn != 1 {
		t.Errorf("result %+v, want the row counted withdrawn", res)
	}
}

// A local delete failing part-way through a batch leaves the facts it
// deleted withdrawn and the ones it did not still queued.
func TestDeleteMany_MidBatchFailureKeepsQueueConsistent(t *testing.T) {
	h, ts := newHoldingStub(t)
	h.fail = true
	s, _, local := newOrchestrator(t, ts.URL)
	var ids []types.FactID
	for _, c := range []string{"first", "stuck", "never-reached"} {
		id, err := s.InsertFact(types.Fact{Content: c, Source: types.SourceUser, CallerUser: "tester"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	raw, err := sql.Open("sqlite", filepath.Join(local.Store.Path(), "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON facts WHEN old.id = '` + string(ids[1]) +
		`' BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END`); err != nil {
		t.Fatal(err)
	}

	deleted, err := s.DeleteMany(ids)
	if err == nil || len(deleted) != 1 || deleted[0] != ids[0] {
		t.Fatalf("DeleteMany = %v, %v; want the first deleted, then the injected failure", deleted, err)
	}
	h.mu.Lock()
	h.fail = false
	h.mu.Unlock()
	if _, err := s.FlushPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, id := range h.holds() {
		got[id] = true
	}
	if got[string(ids[0])] || !got[string(ids[1])] || !got[string(ids[2])] || len(got) != 2 {
		t.Errorf("remote holds %v; want the two undeleted facts, not the deleted one", h.holds())
	}
}

// A withdrawal that cannot run deletes nothing, so the delete can be
// retried rather than leave a deleted fact queued to push.
func TestDeleteMany_WithdrawFailureDeletesNothing(t *testing.T) {
	_, ts := newHoldingStub(t)
	s, _, local := newOrchestrator(t, ts.URL)
	id, err := local.InsertFact(types.Fact{ID: types.NewFactID(), Content: "kept", Source: types.SourceUser, Timestamp: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.queue.Close()
	if deleted, err := s.DeleteMany([]types.FactID{id}); err == nil || len(deleted) != 0 {
		t.Fatalf("DeleteMany = %v, %v; want an error and nothing deleted", deleted, err)
	}
	if f, _ := local.Store.Get(id); f == nil {
		t.Error("the fact was deleted though its queued pushes were not withdrawn")
	}
}
