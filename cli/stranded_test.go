package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// dedupServer is a remote that folds writes the way the hosted server
// does: a dedup_key it already holds, or an id it already holds, is a
// no-op. rows counts the facts it stores.
type dedupServer struct {
	mu   stdsync.Mutex
	keys map[string]bool
	ids  map[string]bool
	rows int
	// reject, when set, fails a write whose content contains it.
	reject string
}

type dedupAdd struct {
	ID        string            `json:"id,omitempty"`
	Content   string            `json:"content"`
	Source    string            `json:"source,omitempty"`
	Project   string            `json:"project,omitempty"`
	DedupKey  string            `json:"dedup_key,omitempty"`
	Timestamp string            `json:"timestamp,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// store reports whether the write created a row.
func (s *dedupServer) store(a dedupAdd) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if (a.DedupKey != "" && s.keys[a.DedupKey]) || (a.ID != "" && s.ids[a.ID]) {
		return false
	}
	if a.DedupKey != "" {
		s.keys[a.DedupKey] = true
	}
	if a.ID != "" {
		s.ids[a.ID] = true
	}
	s.rows++
	return true
}

func (s *dedupServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows
}

func startDedupServer(t *testing.T) (*dedupServer, string) {
	t.Helper()
	rec := &dedupServer{keys: map[string]bool{}, ids: map[string]bool{}}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, in dedupAdd) (*mcp.CallToolResult, any, error) {
		rec.mu.Lock()
		reject := rec.reject
		rec.mu.Unlock()
		if reject != "" && strings.Contains(in.Content, reject) {
			return nil, nil, errors.New("rejected")
		}
		msg := "Memory already stored."
		if rec.store(in) {
			msg = "Memory stored (id=" + in.ID + ")."
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory_batch"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		Facts []dedupAdd `json:"facts"`
	}) (*mcp.CallToolResult, any, error) {
		stored := 0
		for _, f := range in.Facts {
			if rec.store(f) {
				stored++
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"stored": stored, "deduped": len(in.Facts) - stored, "skipped": 0, "failed": 0},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return rec, ts.URL
}

func queueLen(t *testing.T) int {
	t.Helper()
	dir, err := hostedDir("pending")
	if err != nil {
		t.Fatal(err)
	}
	q, err := pending.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	st, _ := q.Stats()
	return st.Pending
}

// Facts uploaded by a full push have no local dedup key and live on the
// server under other ids (the batch path sends none). --stranded
// re-sends them under the same deterministic dedup key, so the server
// folds every one: no duplicate. Only the fact that never left reaches
// it as new.
func TestPushStranded_DoesNotDuplicateFullPushUploads(t *testing.T) {
	rec, url := startDedupServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 5)

	if err := runPushAll("", 2, 1, nil); err != nil {
		t.Fatalf("push --all: %v", err)
	}
	if n := rec.count(); n != 5 {
		t.Fatalf("server holds %d facts after push --all, want 5", n)
	}

	if _, err := memDB.Insert("written by the local MCP, never pushed", types.SourceUser, time.Now(),
		map[string]string{"caller_user": "alice"}); err != nil {
		t.Fatal(err)
	}
	for run := 0; run < 2; run++ {
		if err := runPushQueue("", 30*time.Second, strandedMode{on: true, yes: true}); err != nil {
			t.Fatalf("push --stranded (run %d): %v", run, err)
		}
		if n := rec.count(); n != 6 {
			t.Fatalf("server holds %d facts after push --stranded run %d, want 6 (5 folded, 1 new)", n, run)
		}
		if n := queueLen(t); n != 0 {
			t.Fatalf("%d fact(s) left queued after run %d", n, run)
		}
	}
}

// `shmem add --batch` in hosted mode lands locally and queues and
// pushes every fact, as a single add does.
func TestRunAddBatch_HostedQueuesAndPushes(t *testing.T) {
	rec, url := startDedupServer(t)
	configureRemote(t, url)
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "alice")

	cleanup := withStdin(t, strings.Join([]string{
		`{"content": "first batched fact"}`,
		`{"content": "second batched fact", "metadata": {"kind": "note"}}`,
		`{"content": "` + strings.Repeat("x", types.MaxFactSize+1) + `"}`,
	}, "\n"))
	defer cleanup()
	if err := runAddBatch("", "user"); err != nil {
		t.Fatalf("add --batch: %v", err)
	}

	local, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	facts, _ := local.Store.All()
	if len(facts) != 2 {
		t.Fatalf("local holds %d facts, want 2 (oversized skipped)", len(facts))
	}
	for _, f := range facts {
		if f.DedupKey == "" || f.CallerUser != "alice" {
			t.Errorf("batched fact missing sync stamping: %+v", f)
		}
	}
	// The post-write push is bounded; whatever it didn't reach, a drain does.
	if err := runPushQueue("", 30*time.Second, strandedMode{}); err != nil {
		t.Fatal(err)
	}
	if n := rec.count(); n != 2 {
		t.Errorf("server holds %d facts, want 2", n)
	}
	if n := queueLen(t); n != 0 {
		t.Errorf("%d fact(s) left queued", n)
	}
}

// captureStdout runs fn and returns what it printed.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = orig }()
	fn()
	w.Close()
	os.Stdout = orig
	return <-done
}

// --stranded lists what it would push and pushes only on a yes: a "no"
// or a non-interactive stdin without --yes pushes nothing.
func TestPushStranded_ListsAndConfirms(t *testing.T) {
	rec, url := startDedupServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 0)
	id, err := memDB.Insert("written by the local MCP\nand never pushed to the server at all, which is the bug", types.SourceUser,
		time.Date(2026, 9, 1, 9, 30, 0, 0, time.Local), map[string]string{"caller_user": "alice"})
	if err != nil {
		t.Fatal(err)
	}

	origIn, origTTY := strandedIn, strandedInteractive
	t.Cleanup(func() { strandedIn, strandedInteractive = origIn, origTTY })
	run := func(interactive bool, answer string, yes bool) string {
		t.Helper()
		strandedInteractive = func() bool { return interactive }
		strandedIn = strings.NewReader(answer)
		return captureStdout(t, func() {
			if err := runPushQueue("", 30*time.Second, strandedMode{on: true, yes: yes}); err != nil {
				t.Fatal(err)
			}
		})
	}

	out := run(false, "", false)
	for _, want := range []string{"1 fact(s)", string(id)[:8], "2026-09-01 09:30", "written by the local MCP and never pushed", "--yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("non-interactive listing lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "which is the bug") {
		t.Errorf("listing line not truncated:\n%s", out)
	}
	if rec.count() != 0 || queueLen(t) != 0 {
		t.Fatalf("non-interactive run without --yes pushed or queued (server=%d queued=%d)", rec.count(), queueLen(t))
	}

	if out = run(true, "n\n", false); !strings.Contains(out, "[y/N]") || rec.count() != 0 || queueLen(t) != 0 {
		t.Fatalf("declined run pushed or never asked (server=%d):\n%s", rec.count(), out)
	}
	if run(true, "y\n", false); rec.count() != 1 {
		t.Fatalf("confirmed run: server holds %d facts, want 1", rec.count())
	}
}

// A stranded fact the server confirms is marked pushed and not listed
// again; one whose push fails stays in the queue, so it isn't listed
// either, and the drain retries it until it goes through.
// Share-event facts, which the share flow places on the server itself,
// are never candidates.
func TestPushStranded_ConfirmedFactsLeaveTheList(t *testing.T) {
	rec, url := startDedupServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 0)
	insert := func(content string, meta map[string]string) types.FactID {
		t.Helper()
		meta["caller_user"] = "alice"
		id, err := memDB.Insert(content, types.SourceUser, time.Now(), meta)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	pushed := insert("reaches the server", map[string]string{})
	failed := insert("the server refuses this one", map[string]string{})
	event := insert("[share-event] share 1 fact(s) by alice", map[string]string{"kind": "share-event"})

	origTTY := strandedInteractive
	t.Cleanup(func() { strandedInteractive = origTTY })
	strandedInteractive = func() bool { return false }
	push := func(yes bool) string {
		t.Helper()
		return captureStdout(t, func() {
			_ = runPushQueue("", 30*time.Second, strandedMode{on: true, yes: yes})
		})
	}

	rec.mu.Lock()
	rec.reject = "refuses"
	rec.mu.Unlock()
	if out := push(true); strings.Contains(out, string(event)[:8]) {
		t.Errorf("share-event fact listed as stranded:\n%s", out)
	}
	if n := rec.count(); n != 1 {
		t.Fatalf("server holds %d facts, want 1", n)
	}
	// The failed fact waits in the queue for the drain's retry, so it
	// isn't stranded: the re-run lists nothing and retries it.
	out := push(false)
	if !strings.Contains(out, "No stranded facts") || strings.Contains(out, string(failed)[:8]) ||
		strings.Contains(out, string(pushed)[:8]) || !strings.Contains(out, "failed=1") {
		t.Fatalf("re-run should list nothing and retry the queued fact:\n%s", out)
	}

	rec.mu.Lock()
	rec.reject = ""
	rec.mu.Unlock()
	push(true)
	if n := rec.count(); n != 2 {
		t.Fatalf("server holds %d facts, want 2", n)
	}
	if out = push(false); !strings.Contains(out, "No stranded facts") {
		t.Fatalf("re-run after every push confirmed still lists facts:\n%s", out)
	}
}

// A fact whose computed dedup key another local row already holds (its
// copy pulled back from the server) is never listed: MarkDedupKey
// cannot store the taken key on it, so it would otherwise stay listed
// forever. A stranded fact beside it is pushed, and the list empties.
func TestPushStranded_SkipsFactsWithKeyedTwin(t *testing.T) {
	rec, url := startDedupServer(t)
	configureRemote(t, url)
	memDB := seedLocal(t, 0)
	ts := time.Date(2026, 9, 1, 9, 30, 0, 0, time.Local)
	original, err := memDB.Insert("pushed earlier and pulled back", types.SourceUser, ts, map[string]string{"caller_user": "alice"})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := memDB.Store.Get(original)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memDB.InsertFact(types.Fact{
		Content: stored.Content, Source: types.SourceUser, Timestamp: stored.Timestamp, CallerUser: "alice",
		DedupKey: sync.ComputeDedupKey(stored.Content, stored.CallerUser, stored.Timestamp),
		Metadata: map[string]string{store.ViaKey: store.ViaPull},
	}); err != nil {
		t.Fatal(err)
	}
	stranded, err := memDB.Insert("never pushed", types.SourceUser, ts, map[string]string{"caller_user": "alice"})
	if err != nil {
		t.Fatal(err)
	}

	origTTY := strandedInteractive
	t.Cleanup(func() { strandedInteractive = origTTY })
	strandedInteractive = func() bool { return false }
	push := func(yes bool) string {
		t.Helper()
		return captureStdout(t, func() {
			if err := runPushQueue("", 30*time.Second, strandedMode{on: true, yes: yes}); err != nil {
				t.Fatal(err)
			}
		})
	}

	out := push(true)
	if !strings.Contains(out, "1 fact(s)") || !strings.Contains(out, string(stranded)[:8]) || strings.Contains(out, string(original)[:8]) {
		t.Fatalf("should list only the fact with no keyed twin:\n%s", out)
	}
	if n := rec.count(); n != 1 {
		t.Fatalf("server holds %d facts, want 1", n)
	}
	if out = push(false); !strings.Contains(out, "No stranded facts") {
		t.Fatalf("re-run still lists facts:\n%s", out)
	}
}
