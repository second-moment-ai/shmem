package sync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sweepStub is a remote serving one shared space: its membership
// stream and fact bytes, an empty own-root stream, and a listing that
// can be held open to keep a sweep in flight.
type sweepStub struct {
	ref         string
	memberships []store.Membership
	facts       []types.Fact

	listFacts  atomic.Int32  // list_facts_since calls
	listShared atomic.Int32  // list_shared_projects calls
	hold       chan struct{} // when non-nil, list_shared_projects waits on it
	entered    chan struct{} // signalled when a held listing starts
}

func newSweepStub(t *testing.T, s *sweepStub) string {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "dan"}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(context.Context, *mcp.CallToolRequest, listInput) (*mcp.CallToolResult, any, error) {
		s.listFacts.Add(1)
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": []types.Fact{}, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_shared_projects"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		s.listShared.Add(1)
		if s.hold != nil {
			s.entered <- struct{}{}
			<-s.hold
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Projects shared with you:\n  " + s.ref + " (group=" + s.ref + ", perms=r)\n"}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_memberships_since"}, func(_ context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, any, error) {
		since, _ := time.Parse(time.RFC3339Nano, in.Since)
		rows := []store.Membership{}
		if in.Project == s.ref {
			for _, m := range s.memberships {
				if m.TS.After(since) {
					rows = append(rows, m)
				}
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"memberships": rows, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "get_facts"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		FactIDs []string `json:"fact_ids"`
		Project string   `json:"project,omitempty"`
	}) (*mcp.CallToolResult, any, error) {
		out := []types.Fact{}
		for _, f := range s.facts {
			for _, id := range in.FactIDs {
				if string(f.ID) == id {
					out = append(out, f)
				}
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": out},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return ts.URL
}

// openSynced wires an orchestrator over a local DB and a sync-state
// dir that several orchestrators (standing in for processes) may share.
func openSynced(t *testing.T, local *db.MemoryDB, stateDir, url string) *SyncedMemoryDB {
	t.Helper()
	queue, err := pending.Open(filepath.Join(t.TempDir(), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queue.Close() })
	remote, err := remotedb.New(context.Background(), remotedb.Config{URL: url, Token: "x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	state, err := LoadState(stateDir, url)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Local: local, Remote: remote, Queue: queue, State: state})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func openLocal(t *testing.T) *db.MemoryDB {
	t.Helper()
	memDB, err := db.Open(filepath.Join(t.TempDir(), "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	return memDB
}

// The pre-read pull applies an owner's unshare to a replica already
// swept into a shared space: the replica goes.
func TestPullBeforeRead_AppliesUnshareFromSharedSpace(t *testing.T) {
	const ref = "alice/team"
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	local := openLocal(t)
	replica := insertWithMembership(t, local, "alice's shared note", "alice", ref, store.ViaSweep)
	if _, err := local.Store.AddMembership(replica, ref, "alice", t0); err != nil {
		t.Fatal(err)
	}

	event := unshareEvent([]types.FactID{replica}, time.Now())
	stub := &sweepStub{ref: ref, facts: []types.Fact{event},
		memberships: []store.Membership{{FactID: event.ID, Project: ref, Actor: "alice", TS: event.Timestamp}}}
	url := newSweepStub(t, stub)

	// A space already reconciled and cursored: this pass is incremental.
	stateDir := filepath.Join(t.TempDir(), ".sync")
	st, _ := LoadState(stateDir, url)
	st.SharedCursors = map[string]time.Time{ref: t0}
	st.SharedReconciled = map[string]time.Time{ref: time.Now().Add(-time.Minute)}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	s := openSynced(t, local, stateDir, url)
	if err := s.PullBeforeRead(5 * time.Second); err != nil {
		t.Fatalf("PullBeforeRead: %v", err)
	}
	if f, _ := local.Store.Get(replica); f != nil {
		t.Error("the unshared replica survived the pre-read sweep")
	}
}

// A sync holding the lock makes every other pull skip without touching
// the remote; the pre-read form reports no error.
func TestPullThenRead_SkipsWhileAnotherSyncHoldsLock(t *testing.T) {
	stub := &sweepStub{ref: "alice/team"}
	url := newSweepStub(t, stub)
	stateDir := filepath.Join(t.TempDir(), ".sync")
	s := openSynced(t, openLocal(t), stateDir, url)

	release := trySyncLock(stateDir)
	if release == nil {
		t.Fatal("could not take the sync lock")
	}
	if err := s.PullThenRead(context.Background()); !errors.Is(err, ErrSyncBusy) {
		t.Fatalf("PullThenRead under a held lock = %v, want ErrSyncBusy", err)
	}
	if err := s.PullBeforeRead(time.Second); err != nil {
		t.Fatalf("PullBeforeRead under a held lock = %v, want nil", err)
	}
	s.SweepSharedProjects(context.Background())
	if n := stub.listFacts.Load() + stub.listShared.Load(); n != 0 {
		t.Fatalf("remote saw %d calls while another sync held the lock", n)
	}

	release()
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatalf("PullThenRead after release: %v", err)
	}
	if stub.listFacts.Load() != 1 {
		t.Errorf("list_facts_since calls after release = %d, want 1", stub.listFacts.Load())
	}
}

// Two sweepers racing on one sync state (two processes, or a server's
// ticker and a read): exactly one reaches the remote.
func TestConcurrentSweepers_OnlyOneRuns(t *testing.T) {
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1ms")
	stub := &sweepStub{ref: "alice/team", hold: make(chan struct{}), entered: make(chan struct{}, 1)}
	url := newSweepStub(t, stub)
	stateDir := filepath.Join(t.TempDir(), ".sync")
	local := openLocal(t)
	first := openSynced(t, local, stateDir, url)
	second := openSynced(t, local, stateDir, url)

	var wg stdsync.WaitGroup
	wg.Add(1)
	var firstErr error
	go func() {
		defer wg.Done()
		firstErr = first.PullThenRead(context.Background())
	}()
	select {
	case <-stub.entered: // the first sweep is in flight
	case <-time.After(5 * time.Second):
		t.Fatal("first sweep never reached the listing")
	}
	const racers = 4
	errs := make(chan error, racers)
	for range racers {
		go func() { errs <- second.PullThenRead(context.Background()) }()
	}
	for range racers {
		if err := <-errs; !errors.Is(err, ErrSyncBusy) {
			t.Errorf("concurrent sweeper = %v, want ErrSyncBusy", err)
		}
	}
	close(stub.hold)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("first sweeper: %v", firstErr)
	}
	if n := stub.listShared.Load(); n != 1 {
		t.Errorf("list_shared_projects calls = %d, want 1", n)
	}
	if n := stub.listFacts.Load(); n != 1 {
		t.Errorf("list_facts_since calls = %d, want 1", n)
	}
}

// State another process saved after this one opened survives this
// one's sync: taking the lock reloads the state before any write.
func TestPullThenRead_DoesNotClobberAnotherProcessState(t *testing.T) {
	stub := &sweepStub{ref: "alice/team"}
	url := newSweepStub(t, stub)
	stateDir := filepath.Join(t.TempDir(), ".sync")
	s := openSynced(t, openLocal(t), stateDir, url) // opened (state read) first

	other, _ := LoadState(stateDir, url)
	reconciled := time.Now().Add(-time.Minute).Truncate(time.Second)
	other.SharedReconciled = map[string]time.Time{"bob/notes": reconciled}
	other.SharedCursors = map[string]time.Time{"bob/notes": reconciled}
	other.Account = "dan"
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}

	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := LoadState(stateDir, url)
	if !after.SharedReconciled["bob/notes"].Equal(reconciled) || !after.SharedCursors["bob/notes"].Equal(reconciled) {
		t.Errorf("another process's sweep state was overwritten: reconciled=%v cursors=%v", after.SharedReconciled, after.SharedCursors)
	}
	if after.Account != "dan" {
		t.Errorf("account = %q, want dan", after.Account)
	}
}

// An explicit pull waits for a running sync instead of skipping.
func TestPullThenRead_WaitBlocksUntilLockFrees(t *testing.T) {
	stub := &sweepStub{ref: "alice/team"}
	url := newSweepStub(t, stub)
	stateDir := filepath.Join(t.TempDir(), ".sync")
	s := openSynced(t, openLocal(t), stateDir, url)

	release := trySyncLock(stateDir)
	waited := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- s.PullThenRead(context.Background(), PullOptions{Wait: true, OnWait: func() { waited <- struct{}{} }})
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("pull never reported waiting")
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waiting pull: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting pull did not finish after the lock freed")
	}
	if stub.listFacts.Load() != 1 {
		t.Errorf("list_facts_since calls = %d, want 1", stub.listFacts.Load())
	}
}

func TestClaimBackgroundSweep(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1h")

	if ClaimBackgroundSweep("") != nil {
		t.Fatal("claimed a sweep with no remote configured")
	}

	const url = "http://127.0.0.1:1" // never dialed
	stageRemote(t, root, url, "")
	c := ClaimBackgroundSweep("")
	if c == nil {
		t.Fatal("a never-swept client should claim a background sweep")
	}
	c.Commit()
	if ClaimBackgroundSweep("") != nil {
		t.Error("a second claim within the sweep interval should be refused")
	}

	// Due by the marker, but a sweep completed recently.
	marker := filepath.Join(root, ".sync", sweepSpawnMarker)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	st, _ := LoadState(filepath.Join(root, ".sync"), url)
	st.LastSharedSweep = time.Now()
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	if ClaimBackgroundSweep("") != nil {
		t.Error("claimed a sweep that is not due")
	}

	// Due, but a sync is running.
	st.LastSharedSweep = time.Now().Add(-2 * time.Hour)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	release := trySyncLock(filepath.Join(root, ".sync"))
	if ClaimBackgroundSweep("") != nil {
		t.Error("claimed a sweep while another sync holds the lock")
	}
	release()
	c = ClaimBackgroundSweep("")
	if c == nil {
		t.Fatal("a due sweep with the lock free should be claimed")
	}
	c.Release()
}

// A claim released without Commit (the spawn failed) records nothing:
// the next prompt claims again instead of going quiet for an interval.
func TestClaimBackgroundSweep_ReleaseDoesNotRecordSpawn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1h")
	stageRemote(t, root, "http://127.0.0.1:1", "")

	c := ClaimBackgroundSweep("")
	if c == nil {
		t.Fatal("expected a claim")
	}
	c.Release()
	if _, err := os.Stat(filepath.Join(root, ".sync", sweepSpawnMarker)); !os.IsNotExist(err) {
		t.Errorf("a released claim wrote the spawn marker (stat err=%v)", err)
	}
	c = ClaimBackgroundSweep("")
	if c == nil {
		t.Fatal("after a released claim the next prompt should claim again")
	}
	c.Commit()
}

// Hooks racing for the claim: exactly one wins, whether the others
// arrive while it is deciding or after it committed.
func TestClaimBackgroundSweep_ConcurrentClaimsOneWins(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_SWEEP_INTERVAL", "1h")
	stageRemote(t, root, "http://127.0.0.1:1", "")

	held := ClaimBackgroundSweep("")
	if held == nil {
		t.Fatal("expected a claim")
	}
	const racers = 8
	var won atomic.Int32
	var wg stdsync.WaitGroup
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c := ClaimBackgroundSweep(""); c != nil {
				won.Add(1)
				c.Commit()
			}
		}()
	}
	wg.Wait()
	if n := won.Load(); n != 0 {
		t.Errorf("%d hooks claimed while another held the claim", n)
	}
	held.Commit()
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c := ClaimBackgroundSweep(""); c != nil {
				won.Add(1)
				c.Commit()
			}
		}()
	}
	wg.Wait()
	if n := won.Load(); n != 0 {
		t.Errorf("%d hooks claimed after a committed spawn", n)
	}
}

// RefreshAccount persists the account under the sync lock, against the
// state on disk: cursors another process saved after this one opened
// survive.
func TestRefreshAccount_DoesNotClobberAnotherProcessState(t *testing.T) {
	url := newSweepStub(t, &sweepStub{ref: "alice/team"})
	stateDir := filepath.Join(t.TempDir(), ".sync")
	s := openSynced(t, openLocal(t), stateDir, url)

	other, _ := LoadState(stateDir, url)
	cursor := time.Now().Add(-time.Minute).Truncate(time.Second)
	other.SharedCursors = map[string]time.Time{"bob/notes": cursor}
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.RefreshAccount(context.Background()); err != nil || got != "dan" {
		t.Fatalf("RefreshAccount = %q, %v", got, err)
	}
	after, _ := LoadState(stateDir, url)
	if after.Account != "dan" || !after.SharedCursors["bob/notes"].Equal(cursor) {
		t.Errorf("after refresh: account=%q cursors=%v, want dan and the other process's cursor", after.Account, after.SharedCursors)
	}
}

// Called while this orchestrator already holds the sync lock (from
// inside a locked pull), RefreshAccount writes directly instead of
// waiting on its own lock.
func TestRefreshAccount_ReentrantUnderHeldLock(t *testing.T) {
	url := newSweepStub(t, &sweepStub{ref: "alice/team"})
	stateDir := filepath.Join(t.TempDir(), ".sync")
	s := openSynced(t, openLocal(t), stateDir, url)

	release, err := s.acquireSyncLock(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.RefreshAccount(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RefreshAccount waited on the lock its own orchestrator holds")
	}
	if after, _ := LoadState(stateDir, url); after.Account != "dan" {
		t.Errorf("account = %q, want dan persisted under the held lock", after.Account)
	}
}
