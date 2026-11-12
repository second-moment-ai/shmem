package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	stdsync "sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// `shmem pull --all` pages the remote via list_facts_since, advancing
// a client-side cursor. These tests pin that paging contract with a
// stub MCP server that filters a fixed fact set by `since`.

type listSinceArgs struct {
	Since   string `json:"since"`
	Limit   int    `json:"limit,omitempty"`
	Project string `json:"project,omitempty"`
}

// pullRecording captures every list_facts_since call's cursor so tests
// can assert the cursor advanced between pages.
type pullRecording struct {
	mu     stdsync.Mutex
	sinces []time.Time
}

func (r *pullRecording) record(since time.Time) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sinces = append(r.sinces, since)
	return len(r.sinces)
}

func (r *pullRecording) snapshot() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]time.Time, len(r.sinces))
	copy(out, r.sinces)
	return out
}

// stubPullServer serves `serverFacts` through list_facts_since with
// strictly-after `since` filtering, at most pageSize facts per call.
// After maxCalls it returns an empty terminal page, so a client whose
// cursor never advances fails assertions instead of hanging the test.
func stubPullServer(t *testing.T, serverFacts []types.Fact, pageSize, maxCalls int) (*pullRecording, string) {
	t.Helper()
	rec := &pullRecording{}

	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(_ context.Context, _ *mcp.CallToolRequest, in listSinceArgs) (*mcp.CallToolResult, any, error) {
		since, err := time.Parse(time.RFC3339Nano, in.Since)
		if err != nil {
			t.Errorf("unparseable since %q: %v", in.Since, err)
		}
		calls := rec.record(since)

		var page []types.Fact
		hasMore := false
		if calls <= maxCalls {
			var matched []types.Fact
			for _, f := range serverFacts {
				if f.Timestamp.After(since) {
					matched = append(matched, f)
				}
			}
			page = matched
			if len(page) > pageSize {
				page = page[:pageSize]
				hasMore = true
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{
				"facts":    page,
				"has_more": hasMore,
			},
			Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return rec, ts.URL
}

func makeRemoteFacts(n int, base time.Time) []types.Fact {
	facts := make([]types.Fact, n)
	for i := range facts {
		content := "remote fact " + string(rune('a'+i))
		ts := base.Add(time.Duration(i) * time.Minute)
		facts[i] = types.Fact{
			ID:         types.NewFactID(),
			Content:    content,
			Source:     types.SourceUser,
			Timestamp:  ts,
			CallerUser: "sparks",
			DedupKey:   shsync.ComputeDedupKey(content, "sparks", ts),
		}
	}
	return facts
}

// Regression test for the re-pull hang (issue #387): when an entire
// page dedups against locally-held facts, the cursor must still
// advance past that page. Before the fix the dedup `continue` skipped
// the cursor advance, so page 1 was re-fetched forever (observed live:
// fetched=3,021,500 inserted=0 until the deadline killed it).
func TestPullAll_CursorAdvancesWhenWholePageDedups(t *testing.T) {
	base := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	remoteFacts := makeRemoteFacts(4, base)

	// Page size 2: page 1 is facts 0-1, which the local DB already
	// holds, so the whole first page dedups.
	rec, url := stubPullServer(t, remoteFacts, 2, 6)
	configureRemote(t, url)

	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	for _, f := range remoteFacts[:2] {
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	if err := runPullAll("", 10*time.Second, ""); err != nil {
		t.Fatalf("pull --all: %v", err)
	}

	sinces := rec.snapshot()
	if len(sinces) != 2 {
		t.Fatalf("expected 2 pages (dedup page, then rest), got %d calls with cursors %v", len(sinces), sinces)
	}
	// The core regression assertion: the second page's cursor must be
	// past the fully-deduped first page, not still at epoch.
	if !sinces[1].After(sinces[0]) {
		t.Errorf("cursor did not advance after all-dedup page: page1 since=%v page2 since=%v", sinces[0], sinces[1])
	}
	if want := remoteFacts[1].Timestamp; !sinces[1].Equal(want) {
		t.Errorf("page 2 cursor = %v, want last fact of page 1 (%v)", sinces[1], want)
	}

	// Facts 2-3 must have been inserted locally exactly once.
	for _, f := range remoteFacts[2:] {
		got, err := memDB.Store.FindByDedupKey(f.DedupKey)
		if err != nil || got == nil {
			t.Errorf("fact %q not pulled locally (err=%v)", f.Content, err)
		}
	}
}

// A fresh pull (nothing held locally) inserts everything and pages to
// completion.
func TestPullAll_FreshPullInsertsEverything(t *testing.T) {
	base := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	remoteFacts := makeRemoteFacts(5, base)

	rec, url := stubPullServer(t, remoteFacts, 2, 6)
	configureRemote(t, url)

	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })

	if err := runPullAll("", 10*time.Second, ""); err != nil {
		t.Fatalf("pull --all: %v", err)
	}
	// 5 facts at page size 2 → 3 pages.
	if got := len(rec.snapshot()); got != 3 {
		t.Errorf("expected 3 pages, got %d", got)
	}
	for _, f := range remoteFacts {
		got, err := memDB.Store.FindByDedupKey(f.DedupKey)
		if err != nil || got == nil {
			t.Errorf("fact %q not pulled locally (err=%v)", f.Content, err)
		}
	}
}

// Facts stored before the dedup_key column existed have a NULL key, so
// the dedup-key lookup misses them on a re-pull. The fact id check must
// catch them first — before the fix, the insert aborted the whole sweep
// with "UNIQUE constraint failed: facts.id".
func TestPullAll_DedupsByIDWhenLocalFactLacksDedupKey(t *testing.T) {
	base := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	remoteFacts := makeRemoteFacts(3, base)

	_, url := stubPullServer(t, remoteFacts, 10, 3)
	configureRemote(t, url)

	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })

	// Seed a legacy local copy: same id as the remote fact, no dedup_key.
	legacy := remoteFacts[0]
	legacy.DedupKey = ""
	if _, err := memDB.InsertFact(legacy); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := runPullAll("", 10*time.Second, ""); err != nil {
		t.Fatalf("pull --all: %v", err)
	}

	// The legacy fact must exist exactly once; the rest must have landed.
	got, err := memDB.Store.Get(remoteFacts[0].ID)
	if err != nil || got == nil {
		t.Fatalf("legacy fact missing after pull (err=%v)", err)
	}
	for _, f := range remoteFacts[1:] {
		got, err := memDB.Store.FindByDedupKey(f.DedupKey)
		if err != nil || got == nil {
			t.Errorf("fact %q not pulled locally (err=%v)", f.Content, err)
		}
	}
}

// A delete event in the walk deletes the local copy it names, even one
// an earlier --all stored without a pulled-copy marker, and is not
// stored itself.
func TestPullAll_AppliesDeleteEvents(t *testing.T) {
	base := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	remoteFacts := makeRemoteFacts(2, base)
	gone := remoteFacts[0]
	ev := types.Fact{
		ID: types.NewFactID(), Content: "[share-event] delete 1 fact(s) by sparks", Source: types.SourceTool,
		Timestamp: base.Add(time.Hour), CallerUser: "sparks",
		Metadata: map[string]string{"kind": "share-event", "event": shsync.DeleteEvent, "fact_ids": string(gone.ID)},
	}
	_, url := stubPullServer(t, append(remoteFacts[1:], ev), 10, 3)
	configureRemote(t, url)

	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	if _, err := memDB.InsertFact(gone); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := runPullAll("", 10*time.Second, ""); err != nil {
		t.Fatalf("pull --all: %v", err)
	}
	if f, _ := memDB.Store.Get(gone.ID); f != nil {
		t.Error("pull --all kept a fact a delete event names")
	}
	if f, _ := memDB.Store.Get(ev.ID); f != nil {
		t.Error("pull --all stored the delete event")
	}
	if f, _ := memDB.Store.Get(remoteFacts[1].ID); f == nil {
		t.Error("pull --all did not import the surviving fact")
	}
}
