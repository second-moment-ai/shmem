package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

// OpenHosted wraps local with a SyncedMemoryDB targeting the named
// remote ("" = default). Returns (nil, no-op closer) when no remote is
// configured or setup fails — hosted mode is never required. When the
// remote is configured but unreachable, returns a usable orchestrator
// with a nil remote: writes still queue for later.
//
// The pending queue and sync-cursor state live under the shmem root
// (honoring SHMEM_ROOT), so sandboxed roots never share a queue with
// the production ~/.shmem — a sandbox write must not be drainable
// toward a production remote.
func OpenHosted(local *db.MemoryDB, remoteName string) (*SyncedMemoryDB, func()) {
	return openHosted(local, remoteName, true)
}

// OpenHostedQueue is OpenHosted without dialing the remote: writes
// through it land locally and join the pending queue, and nothing
// waits on the network. For a caller that drains the queue elsewhere
// (the local shmem-mcp's background drain) rather than in line.
func OpenHostedQueue(local *db.MemoryDB, remoteName string) (*SyncedMemoryDB, func()) {
	return openHosted(local, remoteName, false)
}

func openHosted(local *db.MemoryDB, remoteName string, dial bool) (*SyncedMemoryDB, func()) {
	store, err := remotes.Load()
	if err != nil {
		return nil, func() {}
	}
	r, ok := store.Get(remoteName)
	if !ok {
		return nil, func() {}
	}

	root, ok := hostedRoot()
	if !ok {
		return nil, func() {}
	}
	mkdir := func(sub string) (string, bool) {
		dir := filepath.Join(root, sub)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", false
		}
		return dir, true
	}

	queue, err := pending.OpenAt(storeloc.Location{Root: root})
	if err != nil {
		return nil, func() {}
	}
	syncDir, ok := mkdir(".sync")
	if !ok {
		queue.Close()
		return nil, func() {}
	}
	state, err := LoadState(syncDir, r.URL)
	if err != nil {
		queue.Close()
		return nil, func() {}
	}

	var remote *remotedb.RemoteMemoryDB
	var dialErr error
	if dial {
		// Tight connect budget — hooks run synchronously.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		remote, dialErr = remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	}

	synced, err := New(Config{Local: local, Remote: remote, Queue: queue, State: state, Account: state.Account, DialErr: dialErr})
	if err != nil {
		if remote != nil {
			remote.Close()
		}
		queue.Close()
		return nil, func() {}
	}
	closer := func() {
		if remote != nil {
			remote.Close()
		}
		queue.Close()
	}
	return synced, closer
}

// CachedAccount returns the account identity cached for the named
// remote ("" = default), read from the sync state without dialing.
// Empty when no remote is configured or the account was never learned
// — callers keep the store's writer-is-owner fallback in that case.
// For writes that cannot go through InsertFact (which stamps this
// itself), such as the sharing flow's event facts placed remotely by
// their own path.
func CachedAccount(remoteName string) string {
	store, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, ok := store.Get(remoteName)
	if !ok {
		return ""
	}
	root, ok := hostedRoot()
	if !ok {
		return ""
	}
	state, err := LoadState(filepath.Join(root, ".sync"), r.URL)
	if err != nil {
		return ""
	}
	return state.Account
}

// CachedPeople returns the display names, by account, that the named
// remote ("" = default) last reported (State.People), or nil when none
// are cached.
func CachedPeople(remoteName string) map[string]string {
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
	state, err := LoadState(filepath.Join(root, ".sync"), r.URL)
	if err != nil {
		return nil
	}
	return state.People
}

// ResetAccountState starts the named remote's sync over for account:
// every cursor is dropped, so the next pull catches up on that
// account's last 30 days instead of resuming where another account's
// sync stopped, and a fresh history download is recorded for the rest
// of its history (see RequestHistoryDownload, DownloadHistory).
func ResetAccountState(remoteName, account string) error {
	store, err := remotes.Load()
	if err != nil {
		return err
	}
	r, ok := store.Get(remoteName)
	if !ok {
		return fmt.Errorf("%w: %q", remotes.ErrNotFound, remoteName)
	}
	root, ok := hostedRoot()
	if !ok {
		return fmt.Errorf("no shmem root for sync state")
	}
	dir := filepath.Join(root, ".sync")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	st := &State{path: filepath.Join(dir, "state.json"), RemoteURL: r.URL, Account: account}
	if err := st.Save(); err != nil {
		return err
	}
	return resetHistory(dir, r.URL, account)
}

// LastAccount is the account this root last synced as, read from its
// sync state whether or not a remote is still configured ("" when it
// never synced). Logout removes the remote but leaves the state, and
// the facts login re-owned to that account are still this machine's
// own: reads that ask "is this mine" keep recognizing them. Not for
// stamping writes; that is CachedAccount.
func LastAccount() string {
	root, ok := hostedRoot()
	if !ok {
		return ""
	}
	data, ok, err := readSyncState(filepath.Join(root, ".sync", "state.json"))
	if err != nil || !ok {
		return ""
	}
	var on disk
	if json.Unmarshal(data, &on) != nil {
		return ""
	}
	return on.Account
}
