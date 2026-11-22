package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Hosted-mode plumbing. When ~/.shmem/remotes.json has a default
// remote (or the one named by openHostedSyncFor's argument), the CLI
// wraps its local MemoryDB with a sync.SyncedMemoryDB. Failures fall
// back to local-only — hosted is never required for the CLI to work.
// Remote config moved from env vars to remotes.json in issue #119.

// hostedEnabled reports whether a default remote is configured.
func hostedEnabled() bool {
	s, err := remotes.Load()
	if err != nil {
		return false
	}
	_, ok := s.DefaultRemote()
	return ok
}

// cachedAccountIdentity returns the account identity cached in the sync
// state for the default remote ("" when unknown or local-only). Pure
// read — never touches the network.
func cachedAccountIdentity() string {
	s, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, ok := s.DefaultRemote()
	if !ok {
		return ""
	}
	syncDir, err := hostedDir(".sync")
	if err != nil {
		return ""
	}
	state, err := sync.LoadState(syncDir, r.URL)
	if err != nil {
		return ""
	}
	return state.Account
}

// hostedDir resolves under GetShmemRoot (SHMEM_ROOT-aware) like every other
// data-plane path. The pending queue and sync cursors are per-root state: a
// second root sharing production's cursor would advance it and make the
// production client skip pulled pages, and its queued writes would be pushed
// by the production client.
func hostedDir(subdir string) (string, error) {
	dir := filepath.Join(projects.GetShmemRoot(), subdir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("hosted: create %s: %w", dir, err)
	}
	return dir, nil
}

// openHostedSync wraps local with a SyncedMemoryDB targeting the
// default remote. Returns (nil, no-op) when no remote is configured.
func openHostedSync(local *db.MemoryDB) (*sync.SyncedMemoryDB, func()) {
	return openHostedSyncFor(local, "")
}

// openHostedSyncFor opens against a specific named remote. Empty name
// resolves to the default. Used by `shmem push` / `shmem pull` so the
// user can target a non-default remote explicitly; the hot-path
// callers (add, ask, hook, query) always use the default.
//
// When configured-but-offline, returns a usable orchestrator with
// Remote: nil — writes still queue for later.
func openHostedSyncFor(local *db.MemoryDB, remoteName string) (*sync.SyncedMemoryDB, func()) {
	// Hosted sync belongs to the active DB and nothing else. When the
	// caller pointed a command at some other database — `shmem ask -t
	// ./corpus`, `shmem add -t ./scratch` — syncing it to the user's
	// remote is never what they asked for, and it corrupts data in both
	// directions:
	//
	//   read side   pullIfHosted pulls the user's remote INTO the target
	//               tree. Observed: reading a curated 79,523-fact corpus
	//               with `ask -t` injected four unrelated facts from the
	//               user's own memory into a dataset being prepared for
	//               an outside advisor.
	//   write side  `add -t ./scratch` pushes that tree's facts OUT to
	//               the user's real remote.
	//
	// And the pull has a second-order cost that outlives the command: the
	// sync cursor is keyed on the remote URL alone (LoadState below), with
	// no idea which local DB it just pulled into. Pulling into a scratch
	// tree advances the shared cursor, so the ACTIVE DB never pulls that
	// window again — silent, permanent loss of facts written on other
	// machines. Keeping sync off non-active DBs is what makes the shared
	// cursor safe.
	store, err := remotes.Load()
	if err != nil {
		if globalFlags.Verbose {
			fmt.Fprintf(os.Stderr, "warning: hosted mode disabled (load remotes: %v)\n", err)
		}
		return nil, func() {}
	}
	r, ok := store.Get(remoteName)
	if !ok {
		// Silent when no remote is configured — this is the
		// expected state for local-only users.
		return nil, func() {}
	}

	// Checked after the remote lookup, not before: a local-only user
	// running `ask -t ./corpus` has nothing to sync and needs no warning.
	// This fires only when a remote IS configured, i.e. when sync would
	// otherwise have run against the wrong database.
	if !isActiveDB(local) {
		warn.Warnf("hosted",
			"hosted sync skipped: this command targets %s, not the active database (%s) — "+
				"facts will not be pulled from or pushed to your remote",
			displayPath(local), projects.GetActiveDBPath())
		return nil, func() {}
	}

	queueDir, err := hostedDir("pending")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: hosted mode disabled (pending dir: %v)\n", err)
		return nil, func() {}
	}
	queue, err := pending.Open(queueDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: hosted mode disabled (queue open: %v)\n", err)
		return nil, func() {}
	}

	syncDir, err := hostedDir(".sync")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: hosted mode disabled (sync dir: %v)\n", err)
		_ = queue.Close()
		return nil, func() {}
	}
	state, err := sync.LoadState(syncDir, r.URL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: hosted mode disabled (sync state: %v)\n", err)
		_ = queue.Close()
		return nil, func() {}
	}

	// Tight connect budget — hooks run synchronously. Failure leaves
	// remote=nil; SyncedMemoryDB handles that by skipping pushes.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	remote, rerr := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	if rerr != nil && globalFlags.Verbose {
		fmt.Fprintf(os.Stderr, "warning: hosted remote unreachable; queuing writes for later (%v)\n", rerr)
	}

	synced, err := sync.New(sync.Config{Local: local, Remote: remote, Queue: queue, State: state, Account: state.Account, DialErr: rerr})
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: hosted mode disabled (sync new: %v)\n", err)
		if remote != nil {
			_ = remote.Close()
		}
		_ = queue.Close()
		return nil, func() {}
	}

	closer := func() {
		if remote != nil {
			_ = remote.Close()
		}
		_ = queue.Close()
	}
	return synced, closer
}

// pullIfHosted is the pre-read hook for read commands. Silent on
// failure — reads work against whatever's in local SQLite. The local
// MCP server's read tools run the same sync.PullBeforeRead.
func pullIfHosted(local *db.MemoryDB) {
	s, closer := openHostedSync(local)
	if s == nil {
		return
	}
	defer closer()

	err := s.PullBeforeRead(sync.ReadPullBudget)
	switch {
	case sync.IsRefusal(err):
		// The answer below is fine; what the user needs to know is that
		// this machine isn't syncing, in plain words, not the refusal.
		remotes.WarnSignedOut(defaultRemoteURL(), true)
		if globalFlags.Verbose {
			fmt.Fprintf(os.Stderr, "warning: sync pull failed (continuing with local data): %v\n", err)
		}
	case err != nil && globalFlags.Verbose:
		fmt.Fprintf(os.Stderr, "warning: sync pull failed (continuing with local data): %v\n", err)
	}
}

// defaultRemoteURL is the default remote's URL ("" when none).
func defaultRemoteURL() string {
	s, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, _ := s.DefaultRemote()
	return r.URL
}

// remoteLabel names a remote the way other surfaces do, by its host:
// "shmem.example.com", or "work (shmem.example.com)" when the remote's
// name differs from its host.
func remoteLabel(r remotes.Remote) string {
	host := login.HostOf(r.URL)
	if r.Name == "" || r.Name == host {
		return host
	}
	return r.Name + " (" + host + ")"
}

// remoteRefusedError turns a credential refusal (sync.IsRefusal) into
// the message push and pull report: which server, what it means, and
// how to sign back in. Any other error is returned unchanged.
func remoteRefusedError(remoteName string, err error) error {
	var signedOut *remotes.SignedOutError
	switch {
	case errors.As(err, &signedOut):
		return signedOut
	case !errors.Is(err, remotedb.ErrUnauthorized):
		return err
	}
	where := "the server"
	if s, lerr := remotes.Load(); lerr == nil {
		if r, ok := s.Get(remoteName); ok {
			where = login.HostOf(r.URL)
		}
	}
	return &refusedError{server: where}
}

// unreachableError says plainly that the server at serverURL couldn't
// be reached, as login does (login.UnreachableError), when err is the
// network failing; any other error is returned unchanged.
func unreachableError(serverURL string, err error) error {
	if !login.IsUnreachable(err) {
		return err
	}
	return &login.UnreachableError{Host: login.HostOf(serverURL), Err: err}
}

// remoteURL is the named remote's URL ("" for the default; "" when
// there is none).
func remoteURL(remoteName string) string {
	s, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, _ := s.Get(remoteName)
	return r.URL
}

// refusedError is a 401 from the server, said plainly. It matches
// remotedb.ErrUnauthorized.
type refusedError struct{ server string }

func (e *refusedError) Error() string {
	return fmt.Sprintf("signed out of %s: it no longer accepts this machine's sign-in, so memory isn't syncing. shmem login to sync again", e.server)
}

func (e *refusedError) Unwrap() error { return remotedb.ErrUnauthorized }

// displayPath renders a database's location for diagnostics.
func displayPath(local *db.MemoryDB) string {
	if local == nil {
		return "(none)"
	}
	return local.Path()
}

// isActiveDB reports whether the opened database is the one hosted sync is
// allowed to touch — the active DB that GetActiveDBPath resolves to.
//
// Paths are compared after symlink resolution and cleaning, so `-t .`,
// `-t ./db/`, and an absolute path to the active DB all still count as the
// active DB. A nil database, or a path that cannot be resolved, is treated
// as NOT active: the failure mode of skipping sync is a stale read, while
// the failure mode of syncing the wrong database is data corruption.
func isActiveDB(local *db.MemoryDB) bool {
	if local == nil {
		return false
	}
	resolve := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			return ""
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			return filepath.Clean(real)
		}
		// Not yet on disk (first run creates it lazily) — Abs is enough.
		return filepath.Clean(abs)
	}
	got, want := resolve(local.Path()), resolve(projects.GetActiveDBPath())
	return got != "" && got == want
}
