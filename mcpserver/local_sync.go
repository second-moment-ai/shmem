package mcpserver

import (
	"cmp"
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"os"
	stdsync "sync"
	"sync/atomic"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// Local-install sync. A shmem-mcp run by an agent host over STDIO
// (Claude Desktop's "command": "shmem-mcp") serves the user's own local
// database, and when the user has a hosted remote configured that
// database is a replica: teammates' shares and their deletions reach it
// only through the pull-and-sweep. The CLI runs that before every read
// (pullIfHosted); the local server does the same before its read tools
// and on a background ticker, so an agent that reads only through MCP
// never sees a copy staler than the sweep interval.
//
// Hosted multi-tenant shmem-mcp (HTTP transport, per-token roots) IS the
// remote, serving from its own store; it must never pull from anywhere.
// So local sync is off unless the STDIO entry point enables it, and even
// then it skips any request that carries an authenticated user or a
// cross-user root.

// localSyncEnabled gates the pre-read pull. Set only by EnableLocalSync.
var localSyncEnabled atomic.Bool

// tickPullBudget bounds one background tick. Nothing waits on it, so
// it can afford a slow route or a backlog.
const tickPullBudget = time.Minute

// EnableLocalSync turns on the pre-read pull for this process's read
// tools. Called by the STDIO entry point only; returns a func that
// turns it back off.
func EnableLocalSync() (disable func()) {
	localSyncEnabled.Store(true)
	return func() { localSyncEnabled.Store(false) }
}

// syncBeforeRead runs the same bounded pre-read pull-and-sweep as the
// CLI's read commands when this is a local install with a hosted remote. Silent: a failed or skipped
// pull leaves the read to answer from local data.
func syncBeforeRead(scope RequestScope) {
	if !localSyncEnabled.Load() || scope.User != "" || scope.Root != "" {
		return
	}
	// No remote configured (the common install) costs one small file
	// read and never opens a database.
	if !sync.RemoteConfigured("") {
		return
	}
	withLocalSync(func(s *sync.SyncedMemoryDB) {
		_ = s.PullBeforeRead(sync.ReadPullBudget)
	})
}

// withLocalSync opens the active local database wrapped for hosted
// sync and runs fn; nothing happens when no remote is configured. The
// pull gets its own connection, opened per call and closed after,
// rather than the read path's cached one: its writes then land like
// any other process's, which the cache already detects (data_version)
// and reloads, and a pull never races the cache's in-memory indexes.
func withLocalSync(fn func(*sync.SyncedMemoryDB)) {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return
	}
	defer memDB.Close()
	s, closer := sync.OpenHosted(memDB, "")
	if s == nil {
		return
	}
	defer closer()
	fn(s)
}

// localSyncScope reports whether scope is this local install's own
// request with local sync on and a hosted remote configured: the case
// where writes must queue for push as the CLI's do.
func localSyncScope(scope RequestScope) bool {
	return localSyncEnabled.Load() && scope.User == "" && scope.Root == "" && sync.RemoteConfigured("")
}

// queueLocalWrites returns the sync layer over memDB for a local
// write, so it lands locally and joins the pending queue exactly as a
// CLI write does (dedup key, owner stamped from the cached account).
// It does not dial: the push runs in the background after the write
// (drainSoon). Nil for any other request or when no remote is
// configured.
func queueLocalWrites(scope RequestScope, memDB *db.MemoryDB) (*sync.SyncedMemoryDB, func()) {
	if !localSyncScope(scope) {
		return nil, func() {}
	}
	return sync.OpenHostedQueue(memDB, "")
}

// writePushBudget bounds one post-write drain.
const writePushBudget = 30 * time.Second

var (
	drainKick = make(chan struct{}, 1)
	drainOnce stdsync.Once
	drains    stdsync.WaitGroup // kicks accepted but not yet drained; tests wait on it
	// drainsPending counts the same kicks, for a check that can't block.
	drainsPending atomic.Int64
)

// drainSoon pushes the pending queue in the background, so a write's
// tool response never waits on the remote. Kicks coalesce: a burst of
// writes costs one drain in flight plus at most one after it. A drain
// that fails leaves the queue for the next write or the ticker.
func drainSoon() {
	drainOnce.Do(func() {
		go func() {
			for range drainKick {
				withLocalSync(func(s *sync.SyncedMemoryDB) {
					ctx, cancel := context.WithTimeout(context.Background(), writePushBudget)
					defer cancel()
					_, _ = s.FlushPending(ctx)
				})
				drainsPending.Add(-1)
				drains.Done()
			}
		}()
	})
	drains.Add(1)
	drainsPending.Add(1)
	select {
	case drainKick <- struct{}{}:
	default:
		drainsPending.Add(-1)
		drains.Done() // coalesced into the drain already waiting
	}
}

// RunSyncTicker pulls and sweeps every interval (jittered ±10%; 0 means
// the sweep interval, SHMEM_SWEEP_INTERVAL) until ctx ends, so a
// long-running local server that sits idle still converges on
// teammates' shares and deletions. Each tick also drains the pending
// write queue over the same connection. A tick in flight when ctx ends
// is cancelled with it. Run it only for a local install — the STDIO
// entry point — never for the hosted server.
func RunSyncTicker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = sync.SweepInterval()
	}
	for {
		jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(interval))
		t := time.NewTimer(interval + jitter)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		syncTick(ctx)
	}
}

// syncTick is one background pull, sweep, and queue drain.
func syncTick(parent context.Context) {
	withLocalSync(func(s *sync.SyncedMemoryDB) {
		ctx, cancel := context.WithTimeout(parent, tickPullBudget)
		defer cancel()
		if err := s.PullThenRead(ctx); err != nil && !errors.Is(err, sync.ErrSyncBusy) && parent.Err() == nil {
			log.Printf("background sync: %v", err)
		}
		_, _ = s.FlushPending(ctx)
	})
}

// askerIdentities lists the identities that mean "the person asking" for
// ask_memory's synthesis. On the hosted server that is the authenticated
// account alone — the server's own env says nothing about the caller.
// Locally it is the author stamp plus the account, the two spellings a
// local fact's owner can carry; signed out, the account this machine last
// synced as, which login re-owned its memories to.
func askerIdentities(scope RequestScope) []string {
	if scope.User != "" {
		return []string{scope.User}
	}
	return []string{os.Getenv("SHMEM_CALLER_USER"), cmp.Or(sync.CachedAccount(""), sync.LastAccount())}
}

// WaitLocalWrites waits up to timeout for the pushes that writes in this
// process kicked off (drainSoon) to finish. A long-running server never
// needs it; a one-shot process (shmem-mcp call) does, or it would exit
// with its write still queued until the next sync from somewhere else.
// It reports whether the drains finished in time.
func WaitLocalWrites(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		drains.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
