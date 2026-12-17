package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

const (
	testAccount = "dan@example.com"
	testStamp   = "dan@laptop"
)

// cacheAccount records the account identity for the default remote, as
// a previous whoami/push/pull would have.
func cacheAccount(t *testing.T) {
	t.Helper()
	store, err := remotes.Load()
	if err != nil {
		t.Fatal(err)
	}
	r, _ := store.DefaultRemote()
	state, err := sync.LoadState(filepath.Join(os.Getenv("SHMEM_ROOT"), ".sync"), r.URL)
	if err != nil {
		t.Fatal(err)
	}
	state.Account = testAccount
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
}

// queued is how many writes wait in this root's push queue.
func queued(t *testing.T) int {
	t.Helper()
	q, err := pending.Open(filepath.Join(os.Getenv("SHMEM_ROOT"), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	st, err := q.Stats()
	if err != nil {
		t.Fatal(err)
	}
	return st.Pending
}

// waitForAdds waits for every background drain kicked so far, then
// requires the remote to hold n writes and the queue to be empty.
func waitForAdds(t *testing.T, rec *syncRemote, n int) []remoteAdd {
	t.Helper()
	drains.Wait()
	got := rec.received()
	if len(got) != n || queued(t) != 0 {
		t.Fatalf("remote received %d write(s), want %d (still queued: %d)", len(got), n, queued(t))
	}
	return got
}

// localFacts reads the active local database from disk.
func localFacts(t *testing.T) map[types.FactID]types.Fact {
	t.Helper()
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[types.FactID]types.Fact, len(all))
	for _, f := range all {
		out[f.ID] = f
	}
	return out
}

// A local install with a hosted remote: add_memory lands locally and
// reaches the remote under the same id and dedup key, owned by the
// cached account and authored by this machine's stamp.
func TestLocalAddMemoryReachesRemote(t *testing.T) {
	rec := localInstall(t)
	cacheAccount(t)
	t.Setenv("SHMEM_CALLER_USER", testStamp)
	t.Setenv("SHMEM_CALLER_AGENT", "claude-code")
	defer EnableLocalSync()()
	cs := localSession(t)

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: map[string]any{"content": "the burst clamp broke at 40 rps"}})
	if err != nil || res.IsError {
		t.Fatalf("add_memory: %v %+v", err, res)
	}
	got := waitForAdds(t, rec, 1)[0]

	f, ok := localFacts(t)[types.FactID(got.ID)]
	if !ok {
		t.Fatalf("remote got id %q, which is not the local fact's", got.ID)
	}
	if got.Content != f.Content || got.DedupKey == "" || got.DedupKey != f.DedupKey {
		t.Errorf("remote copy %+v does not match local fact %+v", got, f)
	}
	if f.OwnerUser != testAccount || f.CallerUser != testStamp || f.CallerAgent != "claude-code" {
		t.Errorf("local fact owner/author = %q/%q/%q, want %q/%q/claude-code", f.OwnerUser, f.CallerUser, f.CallerAgent, testAccount, testStamp)
	}
}

func TestLocalAddMemoryBatchReachesRemote(t *testing.T) {
	rec := localInstall(t)
	defer EnableLocalSync()()
	cs := localSession(t)

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory_batch", Arguments: map[string]any{
		"facts": []map[string]any{{"content": "first batched fact"}, {"content": "second batched fact", "metadata": map[string]string{"kind": "note"}}},
	}})
	if err != nil || res.IsError {
		t.Fatalf("add_memory_batch: %v %+v", err, res)
	}
	got := waitForAdds(t, rec, 2)
	local := localFacts(t)
	for _, a := range got {
		if f, ok := local[types.FactID(a.ID)]; !ok || f.Content != a.Content {
			t.Errorf("remote got %+v, not a local fact", a)
		}
		if a.Content == "second batched fact" && a.Metadata["kind"] != "note" {
			t.Errorf("batched fact lost its metadata on the way: %v", a.Metadata)
		}
	}
}

// No remote configured: writes stay local and nothing sync-related is
// created on disk.
func TestLocalWritesWithoutRemoteDoNotQueue(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	defer EnableLocalSync()()

	if _, err := AddMemoryFull(newTestLLM(), RequestScope{}, "local only", "user", types.CallerIdentity{}, nil, "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if out, err := AddMemoryBatch(newTestLLM(), RequestScope{}, []BatchAddFact{{Content: "batched, local only"}}, types.CallerIdentity{}); err != nil || out.Stored != 1 {
		t.Fatalf("batch: %+v %v", out, err)
	}
	for _, dir := range []string{"pending", ".sync"} {
		if _, err := os.Stat(filepath.Join(root, dir)); !os.IsNotExist(err) {
			t.Errorf("a write with no remote created %s (stat err=%v)", dir, err)
		}
	}
}

// The hosted server's writes — local sync never enabled, or a request
// carrying an authenticated user or a cross-user root — never queue.
func TestHostedWritesNeverQueue(t *testing.T) {
	rec := localInstall(t)
	root := os.Getenv("SHMEM_ROOT")
	write := func(scope RequestScope) {
		t.Helper()
		if _, err := AddMemoryFull(newTestLLM(), scope, "a hosted write", "user", types.CallerIdentity{User: "bob"}, nil, "", "", time.Time{}); err != nil {
			t.Fatal(err)
		}
		if _, err := AddMemoryBatch(newTestLLM(), scope, []BatchAddFact{{Content: "a hosted batch write"}}, types.CallerIdentity{User: "bob"}); err != nil {
			t.Fatal(err)
		}
	}

	write(RequestScope{}) // local sync off: the HTTP server
	func() {
		defer EnableLocalSync()()
		write(RequestScope{User: "bob"})
		otherRoot := t.TempDir()
		// The cached stores run background work (the ranking backfill,
		// session tracking) that can write into otherRoot while its
		// cleanup removes it; stop them first (cleanups run last-in,
		// first-out).
		t.Cleanup(ResetCacheForTests)
		write(RequestScope{User: "alice", Root: otherRoot, Owner: "bob", CrossUser: true})
	}()

	if _, err := os.Stat(filepath.Join(root, "pending")); !os.IsNotExist(err) {
		t.Errorf("a hosted write opened the push queue (stat err=%v)", err)
	}
	drains.Wait()
	if n := len(rec.received()); n != 0 {
		t.Errorf("hosted writes pushed %d fact(s) to a remote", n)
	}
}

// .shmemignore and the size cap apply before a write can queue, as on
// the CLI: a dropped or oversized fact never reaches the remote, and a
// redacted one reaches it redacted.
func TestLocalWritesFilterBeforeQueueing(t *testing.T) {
	rec := localInstall(t)
	root := os.Getenv("SHMEM_ROOT")
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte("d/DROPME/\nhunter2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	defer EnableLocalSync()()
	l := newTestLLM()

	if msg, err := AddMemoryFull(l, RequestScope{}, "DROPME please", "user", types.CallerIdentity{}, nil, "", "", time.Time{}); err != nil || !strings.Contains(msg, "rejected") {
		t.Fatalf("dropped fact: %q %v", msg, err)
	}
	if _, err := AddMemoryFull(l, RequestScope{}, strings.Repeat("x", MaxFactSize+1), "user", types.CallerIdentity{}, nil, "", "", time.Time{}); err == nil {
		t.Fatal("oversized fact was accepted")
	}
	out, err := AddMemoryBatch(l, RequestScope{}, []BatchAddFact{{Content: "DROPME too"}, {Content: strings.Repeat("y", MaxFactSize+1)}}, types.CallerIdentity{})
	if err != nil || out.Skipped != 2 {
		t.Fatalf("batch: %+v %v, want both skipped", out, err)
	}
	if n := queued(t); n != 0 {
		t.Fatalf("%d filtered write(s) queued", n)
	}

	if _, err := AddMemoryFull(l, RequestScope{}, "the password is hunter2", "user", types.CallerIdentity{}, nil, "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	got := waitForAdds(t, rec, 1)
	if len(got) != 1 || strings.Contains(got[0].Content, "hunter2") {
		t.Errorf("remote received %+v, want only the redacted fact", got)
	}
}

// A dedup key the client chose survives the queue: a retry with the
// same key is a no-op locally, and the remote receives that key.
func TestLocalAddMemoryKeepsClientDedupKey(t *testing.T) {
	rec := localInstall(t)
	defer EnableLocalSync()()
	l := newTestLLM()
	for i := 0; i < 2; i++ {
		msg, err := AddMemoryFull(l, RequestScope{}, "retried write", "user", types.CallerIdentity{}, nil, "", "client-key-1", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 && !strings.Contains(msg, "already stored") {
			t.Errorf("retry with the same dedup key stored again: %q", msg)
		}
	}
	got := waitForAdds(t, rec, 1)
	if len(got) != 1 || got[0].DedupKey != "client-key-1" {
		t.Errorf("remote received %+v, want one write keyed client-key-1", got)
	}
}

// add_memory_batch stamps the caller identity on every fact exactly as
// add_memory does: the local server from env, and a client-asserted
// identity in metadata never wins.
func TestAddMemoryBatchStampsCallerIdentity(t *testing.T) {
	rec := localInstall(t)
	t.Setenv("SHMEM_CALLER_USER", testStamp)
	t.Setenv("SHMEM_CALLER_AGENT", "claude-code")
	defer EnableLocalSync()()
	cs := localSession(t)

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory_batch", Arguments: map[string]any{
		"facts": []map[string]any{
			{"content": "batched with identity"},
			{"content": "batched, asserting someone else", "metadata": map[string]string{"caller_user": "mallory", "caller_agent": "evil"}},
		},
	}})
	if err != nil || res.IsError {
		t.Fatalf("add_memory_batch: %v %+v", err, res)
	}
	waitForAdds(t, rec, 2)
	for _, f := range localFacts(t) {
		if f.CallerUser != testStamp || f.CallerAgent != "claude-code" {
			t.Errorf("%q stamped %q/%q, want %q/claude-code", f.Content, f.CallerUser, f.CallerAgent, testStamp)
		}
		if f.Metadata["caller_user"] != testStamp {
			t.Errorf("%q metadata caller_user = %q", f.Content, f.Metadata["caller_user"])
		}
	}

	// The hosted path stamps the authenticated identity it is handed.
	out, err := AddMemoryBatch(newTestLLM(), RequestScope{User: "bob"}, []BatchAddFact{{Content: "a hosted batch write"}}, types.CallerIdentity{User: "bob", Agent: "codex"})
	if err != nil || out.Stored != 1 {
		t.Fatalf("hosted batch: %+v %v", out, err)
	}
	var found bool
	for _, f := range localFacts(t) {
		if f.Content == "a hosted batch write" {
			found = true
			if f.CallerUser != "bob" || f.CallerAgent != "codex" {
				t.Errorf("hosted batch fact stamped %q/%q, want bob/codex", f.CallerUser, f.CallerAgent)
			}
		}
	}
	if !found {
		t.Fatal("hosted batch fact not stored")
	}
}
