package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// syncRemote is a hosted remote with nothing new, counting the pulls
// that reach it.
type syncRemote struct {
	pulls atomic.Int32 // list_facts_since calls

	mu   stdsync.Mutex
	adds []remoteAdd // add_memory calls, in arrival order
}

// remoteAdd is one add_memory call as the remote received it.
type remoteAdd struct {
	Content  string            `json:"content"`
	Source   string            `json:"source,omitempty"`
	Project  string            `json:"project,omitempty"`
	DedupKey string            `json:"dedup_key,omitempty"`
	ID       string            `json:"id,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Time     string            `json:"timestamp,omitempty"`
}

func (r *syncRemote) received() []remoteAdd {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]remoteAdd(nil), r.adds...)
}

// localInstall points this process at a fresh local root whose default
// remote is a counting stub, as a local install with hosted sync is.
func localInstall(t *testing.T) *syncRemote {
	t.Helper()
	closeCachesOnCleanup(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv("SHMEM_QA_PROVIDER", "mock")

	rec := &syncRemote{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "remote", Version: "test"}, nil)
	type since struct {
		Since   string `json:"since"`
		Limit   int    `json:"limit,omitempty"`
		Project string `json:"project,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(context.Context, *mcp.CallToolRequest, since) (*mcp.CallToolResult, any, error) {
		rec.pulls.Add(1)
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": []types.Fact{}, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_memberships_since"}, func(context.Context, *mcp.CallToolRequest, since) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"memberships": []store.Membership{}, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_shared_projects"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "No shared projects."}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, in remoteAdd) (*mcp.CallToolResult, any, error) {
		rec.mu.Lock()
		rec.adds = append(rec.adds, in)
		rec.mu.Unlock()
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Memory stored (id=" + in.ID + ")."}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	if err := remotes.Add("origin", ts.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	return rec
}

// localSession connects an in-memory client to a fresh server, as an
// agent host does over STDIO.
func localSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	return localSessionAs(t, "agent")
}

// localSessionAs is localSession for a client that names itself name in
// the handshake.
func localSessionAs(t *testing.T, name string) *mcp.ClientSession {
	t.Helper()
	return sessionAs(t, name, false)
}

// hostedSessionAs is localSessionAs on a server built as a hosted one
// (NewServer's hosted), with no token: it serves the same local store.
func hostedSessionAs(t *testing.T, name string) *mcp.ClientSession {
	t.Helper()
	return sessionAs(t, name, true)
}

func sessionAs(t *testing.T, name string, hosted bool) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := NewServer(newTestLLM(), "test", hosted).Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: name, Version: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestLocalReadToolsPullBeforeAnswering(t *testing.T) {
	rec := localInstall(t)
	defer EnableLocalSync()()
	cs := localSession(t)

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"recall_memory", map[string]any{"query": "burst clamp"}},
		{"ask_memory", map[string]any{"question": "what broke the burst clamp?"}},
		{"get_facts", map[string]any{"fact_ids": []string{string(types.NewFactID())}}},
		{"list_facts_since", map[string]any{"since": time.Now().Add(-time.Hour).Format(time.RFC3339Nano)}},
	}
	for _, c := range calls {
		before := rec.pulls.Load()
		// The answer itself may be an error (ask_memory has no LLM
		// here); what matters is that the pull ran before it.
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: c.args}); err != nil {
			t.Fatalf("%s: %v", c.tool, err)
		}
		if rec.pulls.Load() != before+1 {
			t.Errorf("%s did not pull from the hosted remote before answering", c.tool)
		}
	}

	// Writes and diagnostics don't pull.
	before := rec.pulls.Load()
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_stats", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if rec.pulls.Load() != before {
		t.Error("get_stats pulled from the remote")
	}
}

// Without the STDIO entry point's opt-in — the hosted server's case —
// read tools never pull, even with a remote configured.
func TestReadToolsDoNotPullUnlessLocalSyncEnabled(t *testing.T) {
	rec := localInstall(t)
	cs := localSession(t)
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "recall_memory", Arguments: map[string]any{"query": "x"}}); err != nil {
		t.Fatal(err)
	}
	if n := rec.pulls.Load(); n != 0 {
		t.Errorf("recall_memory pulled %d time(s) with local sync off", n)
	}
}

// A request carrying an authenticated user or a cross-user root is the
// multi-tenant server serving someone: never a pull, enabled or not.
func TestSyncBeforeReadSkipsHostedRequests(t *testing.T) {
	rec := localInstall(t)
	defer EnableLocalSync()()
	syncBeforeRead(RequestScope{User: "bob"})
	syncBeforeRead(RequestScope{Root: t.TempDir()})
	if n := rec.pulls.Load(); n != 0 {
		t.Errorf("hosted-shaped requests pulled %d time(s)", n)
	}
	syncBeforeRead(RequestScope{})
	if n := rec.pulls.Load(); n != 1 {
		t.Errorf("a local request pulled %d time(s), want 1", n)
	}
}

func TestRunSyncTickerRunsAndStops(t *testing.T) {
	rec := localInstall(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunSyncTicker(ctx, 20*time.Millisecond)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for rec.pulls.Load() < 2 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("ticker pulled %d time(s) in 10s, want >= 2", rec.pulls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ticker did not stop after its context ended")
	}
	stopped := rec.pulls.Load()
	time.Sleep(100 * time.Millisecond)
	if n := rec.pulls.Load(); n != stopped {
		t.Errorf("ticker pulled after stopping (%d -> %d)", stopped, n)
	}
}

// With no remote configured — the common local install — the pre-read
// check never opens a database.
func TestSyncBeforeReadNoRemoteOpensNothing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	defer EnableLocalSync()()
	syncBeforeRead(RequestScope{})
	if _, err := os.Stat(projects.GetActiveDBPath()); !os.IsNotExist(err) {
		t.Errorf("pre-read check with no remote touched the database (stat err=%v)", err)
	}
}
