package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// One sync at a time. The CLI's pre-read pull, `shmem pull`, the local
// MCP server's pre-read pull and its background ticker, and the
// detached pull a prompt hook spawns can all pull into the same local
// database with the same sync state. A cross-process flock under the
// sync-state dir admits one; the rest skip (background and pre-read
// callers) or wait (an explicit `shmem pull`). The holder reloads the
// state from disk after taking the lock, so cursors another process
// advanced since this one opened are never written back over.

const (
	syncLockName = "sync.lock"
	// sweepClaimLockName arbitrates hooks deciding whether to spawn a
	// background pull (see ClaimBackgroundSweep).
	sweepClaimLockName = "sweep-claim.lock"
	// sweepSpawnMarker records when a prompt hook last spawned a
	// background pull, so a remote that stays unreachable (and so never
	// advances LastSharedSweep) costs one spawn per sweep interval, not
	// one per prompt.
	sweepSpawnMarker = "sweep-spawned"
)

// ErrSyncBusy reports that another sync holds the lock.
var ErrSyncBusy = errors.New("sync: another sync is in progress")

// trySyncLock takes the sync lock under dir without waiting.
func trySyncLock(dir string) func() { return tryLock(dir, syncLockName) }

// SweepInterval is the shared-project sweep debounce
// (SHMEM_SWEEP_INTERVAL, default 2m).
func SweepInterval() time.Duration { return sweepInterval() }

// stateDir is the directory holding this orchestrator's sync state
// ("" for a state that is never persisted).
func (s *SyncedMemoryDB) stateDir() string {
	if s.state.path == "" {
		return ""
	}
	return filepath.Dir(s.state.path)
}

// acquireSyncLock takes the sync lock, reloading the state from disk
// once held. Without wait, a held lock returns ErrSyncBusy at once;
// with wait, it polls until the lock frees or ctx ends.
func (s *SyncedMemoryDB) acquireSyncLock(ctx context.Context, wait bool) (func(), error) {
	dir := s.stateDir()
	if dir == "" {
		return func() {}, nil
	}
	for {
		if release := trySyncLock(dir); release != nil {
			s.reloadState()
			s.mu.Lock()
			s.lockHeld = true
			s.mu.Unlock()
			return func() {
				s.mu.Lock()
				s.lockHeld = false
				s.mu.Unlock()
				release()
			}, nil
		}
		if !wait {
			return nil, ErrSyncBusy
		}
		select {
		case <-ctx.Done():
			return nil, ErrSyncBusy
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// holdsSyncLock reports whether this orchestrator holds the sync lock.
func (s *SyncedMemoryDB) holdsSyncLock() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lockHeld
}

// reloadState replaces the in-memory state with what is on disk now.
// A read that fails keeps the in-memory copy.
func (s *SyncedMemoryDB) reloadState() {
	s.mu.Lock()
	defer s.mu.Unlock()
	fresh, err := LoadState(filepath.Dir(s.state.path), s.state.RemoteURL)
	if err != nil {
		return
	}
	*s.state = *fresh
	if s.account == "" {
		s.account = fresh.Account
	}
}

// ReadPullBudget bounds the pull-and-sweep a read runs before
// answering. 3s was too tight on Cloudflare Tunnel / WARP routes where
// single-page RTT runs 3-5s; 10s covers the typical 1-2-page catch-up
// of a normally-active client, and per-page cursor persistence means a
// slower client still makes forward progress every read.
const ReadPullBudget = 10 * time.Second

// PullBeforeRead is the bounded pull-and-sweep every read surface runs
// before answering from the local database: the CLI's read commands
// and the local MCP server's read tools. A sync already in progress
// elsewhere is not waited on — the read proceeds against local data,
// which that sync is bringing current. Errors are for diagnostics
// only; callers read locally either way.
func (s *SyncedMemoryDB) PullBeforeRead(budget time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if err := s.PullThenRead(ctx); err != nil && !errors.Is(err, ErrSyncBusy) {
		return err
	}
	return nil
}

// SweepClaim is a hook's claim on the next background pull, from
// ClaimBackgroundSweep. Exactly one of Commit or Release must be called.
type SweepClaim struct {
	marker  string
	release func()
}

// Commit records the spawn (so no other hook spawns one within the
// sweep interval) and drops the claim. Call it only after the spawn
// succeeded.
func (c *SweepClaim) Commit() {
	if err := os.WriteFile(c.marker, nil, 0600); err == nil {
		now := time.Now()
		_ = os.Chtimes(c.marker, now, now)
	}
	c.release()
}

// Release drops the claim without recording a spawn, so the next
// prompt tries again — for a spawn that failed.
func (c *SweepClaim) Release() { c.release() }

// ClaimBackgroundSweep returns a claim when a hook should spawn a
// background pull now, nil otherwise. A claim is granted only when a
// remote is configured, the shared-project sweep is due, no hook
// spawned one within the sweep interval, and no sync is running.
//
// The decision is atomic across processes: the claim holds its own
// flock (not the sync lock, which the spawned pull needs) from the
// checks until Commit or Release, so of two hooks racing, one claims
// and the other sees the lock held or the committed marker. Never
// dials: it reads local files only, so a hook can call it without
// adding latency.
func ClaimBackgroundSweep(remoteName string) *SweepClaim {
	store, err := remotes.Load()
	if err != nil {
		return nil
	}
	r, ok := store.Get(remoteName)
	if !ok {
		return nil
	}
	root, ok := hostedRoot()
	if !ok {
		return nil
	}
	dir := filepath.Join(root, ".sync")
	release := tryLock(dir, sweepClaimLockName)
	if release == nil {
		return nil // another hook is deciding right now
	}
	claimed := false
	defer func() {
		if !claimed {
			release()
		}
	}()

	state, err := LoadState(dir, r.URL)
	if err != nil {
		return nil
	}
	interval := sweepInterval()
	if !state.LastSharedSweep.IsZero() && time.Since(state.LastSharedSweep) < interval {
		return nil
	}
	marker := filepath.Join(dir, sweepSpawnMarker)
	if fi, err := os.Stat(marker); err == nil && time.Since(fi.ModTime()) < interval {
		return nil
	}
	syncRelease := trySyncLock(dir)
	if syncRelease == nil {
		return nil // a sync is running now
	}
	syncRelease()
	claimed = true
	return &SweepClaim{marker: marker, release: release}
}

// RemoteConfigured reports whether the named remote ("" = default)
// is configured, from remotes.json alone — no state read, no dial.
func RemoteConfigured(remoteName string) bool {
	store, err := remotes.Load()
	if err != nil {
		return false
	}
	_, ok := store.Get(remoteName)
	return ok
}

// hostedRoot is the shmem root holding the pending queue and sync
// state (SHMEM_ROOT, else ~/.shmem).
func hostedRoot() (string, bool) {
	if root := os.Getenv("SHMEM_ROOT"); root != "" {
		return root, true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(home, ".shmem"), true
}
