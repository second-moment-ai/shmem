// Package keysfile is the reference serverauth provider: a static
// keys.json mapping each bearer token to an identity, reloaded when the
// file changes.
//
// File shape:
//
//	{
//	  "keys": {
//	    "<token>": {"user": "alice", "agent": "claude-code", "root": "/data/alice"}
//	  }
//	}
package keysfile

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/second-moment-ai/shmem/serverauth"
)

// Entry maps an API key to a caller identity and optional data root.
type Entry struct {
	User  string `json:"user"`
	Agent string `json:"agent,omitempty"`
	Root  string `json:"root,omitempty"` // per-user data root (for hosted multi-tenant)
}

// File is the on-disk format of keys.json.
type File struct {
	Keys map[string]Entry `json:"keys"`
}

// Load reads a keys file from disk. Returns nil if the file doesn't exist.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read keys file: %w", err)
	}

	var kf File
	if err := json.Unmarshal(data, &kf); err != nil {
		return nil, fmt.Errorf("parse keys file %s: %w", path, err)
	}
	if len(kf.Keys) == 0 {
		return nil, fmt.Errorf("keys file %s has no keys", path)
	}
	return &kf, nil
}

// Registry holds the live token → identity map for the running
// shmem-mcp server, refreshed automatically when keys.json changes on
// disk. It is both a serverauth.Verifier and a serverauth.Directory.
//
// Before this type existed, shmem-mcp loaded keys.json once at startup
// and baked the map into a closure. Token rotation required `systemctl restart shmem-mcp`, which
// dropped in-flight connections and was easy to forget — the 2026-05
// docs even claimed "reloads on each request", which was untrue and
// actively misled operators.
//
// Reload is triggered two ways:
//
//   - **mtime polling** every reloadInterval (2s). Cheap (one stat
//     per interval) and naturally picks up atomic-rename writes, which
//     is how every shmem rotation script writes the file (os.Replace
//     of a tmp file). The 2s ceiling matches the operator's hand
//     reflex; if you can edit the file faster than 2s, you weren't
//     verifying anyway.
//
//   - **SIGHUP**. Classic Unix idiom for "reload your config now".
//     `sudo systemctl kill -s HUP shmem-mcp` (or `sudo kill -HUP <pid>`)
//     forces an immediate reload without waiting for the poll tick.
//
// All Lookup calls take an RLock, so requests in flight during a reload
// are not blocked — they either see the old key set or the new one,
// never a torn read.
type Registry struct {
	path string

	mu       sync.RWMutex
	keys     map[string]Entry
	mtime    time.Time
	onReload []func()
}

var (
	_ serverauth.Verifier  = (*Registry)(nil)
	_ serverauth.Directory = (*Registry)(nil)
)

// reloadInterval is how often the registry stats keys.json to look
// for changes. Operator-tuned for "type the edit, wait for the prompt
// to come back" — not a high-frequency control loop. A var rather
// than a const so tests can shorten it; not exported because there's
// no production reason to tune it from the outside.
var reloadInterval = 2 * time.Second

// New loads keys.json from path and returns a registry. The
// caller should follow with a Watch call to enable auto-reload.
// Returns an error if the initial load fails so misconfig is loud at
// startup rather than silently leaving the server unauthed.
func New(path string) (*Registry, error) {
	r := &Registry{path: path}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// Lookup checks whether token matches a known key. Iterates the
// registry under RLock using crypto/subtle.ConstantTimeCompare on the
// per-key bytes (no early-out on prefix match across keys; the
// per-comparison constant-time guarantee is what the SDK contract asks
// for).
//
// Returns (Entry{}, false) on miss; the returned Entry is the
// stored value-copy so callers can keep reading after Lookup returns
// without holding the lock.
func (r *Registry) Lookup(token string) (Entry, bool) {
	tb := []byte(token)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for k, e := range r.keys {
		if subtle.ConstantTimeCompare(tb, []byte(k)) == 1 {
			return e, true
		}
	}
	return Entry{}, false
}

// Verify implements serverauth.Verifier.
func (r *Registry) Verify(_ context.Context, token string) (serverauth.Identity, error) {
	e, ok := r.Lookup(token)
	if !ok {
		return serverauth.Identity{}, serverauth.ErrInvalidToken
	}
	return serverauth.Identity{User: e.User, Agent: e.Agent, Root: e.Root}, nil
}

// Users implements serverauth.Directory: every user with a data root,
// mapped to that root. A user holding several keys appears once.
func (r *Registry) Users() map[string]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	users := make(map[string]string, len(r.keys))
	for _, e := range r.keys {
		if e.User != "" && e.Root != "" {
			users[e.User] = e.Root
		}
	}
	return users
}

// OnReload registers fn to run after every successful reload, so a
// consumer of Users (such as the server's cross-user resolution) stays
// in step with the file. It does not run for the load New performs;
// call Users directly for the initial state.
func (r *Registry) OnReload(fn func()) {
	r.mu.Lock()
	r.onReload = append(r.onReload, fn)
	r.mu.Unlock()
}

// Count returns the number of currently loaded keys. Used by the
// startup log line and tests.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.keys)
}

// Reload re-reads keys.json from disk and atomically swaps the
// in-memory map, then runs the OnReload hooks.
//
// Treats a missing or zero-entry file as a transient error rather than
// wiping the live keys — operators sometimes truncate the file briefly
// during a non-atomic edit, and we'd rather hold the last-good set
// than lock everyone out. Atomic-rename writes (the recommended
// pattern) never trip this case because os.Replace flips the visible
// file in one step.
func (r *Registry) Reload() error {
	fi, err := os.Stat(r.path)
	if err != nil {
		return fmt.Errorf("stat keys file: %w", err)
	}
	kf, err := Load(r.path)
	if err != nil {
		return fmt.Errorf("load keys file: %w", err)
	}
	if kf == nil || len(kf.Keys) == 0 {
		// File momentarily absent or empty — keep the previous snapshot
		// rather than open the door wide. Load already errors on
		// a genuinely empty post-parse map; this guard is belt + braces
		// for a race where Stat sees a file that Open then misses.
		return fmt.Errorf("keys file has no keys (kept previous %d entries)", r.Count())
	}

	r.mu.Lock()
	prev := len(r.keys)
	r.keys = kf.Keys
	r.mtime = fi.ModTime()
	hooks := r.onReload
	r.mu.Unlock()

	for _, fn := range hooks {
		fn()
	}

	if prev == 0 {
		log.Printf("shmem-mcp: keys.json loaded (%d entries)", len(kf.Keys))
	} else if prev != len(kf.Keys) {
		log.Printf("shmem-mcp: keys.json reloaded (%d → %d entries)", prev, len(kf.Keys))
	} else {
		log.Printf("shmem-mcp: keys.json reloaded (%d entries, count unchanged)", len(kf.Keys))
	}
	return nil
}

// Watch starts the auto-reload machinery — an mtime poller and a SIGHUP
// handler — and runs them until ctx is cancelled. Call once.
//
// signal.Notify is called synchronously before spawning the goroutine so
// that callers (including tests) can send SIGHUP immediately after Watch
// returns without racing against handler registration.
func (r *Registry) Watch(ctx context.Context) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP)
	go r.pollLoop(ctx, reloadInterval)
	go r.signalLoop(ctx, sigCh)
}

func (r *Registry) pollLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fi, err := os.Stat(r.path)
			if err != nil {
				// File temporarily gone — don't spam logs; the next
				// successful stat after a write will pick up the change.
				continue
			}
			r.mu.RLock()
			last := r.mtime
			r.mu.RUnlock()
			if fi.ModTime().After(last) {
				if err := r.Reload(); err != nil {
					log.Printf("shmem-mcp: keys.json auto-reload failed: %v", err)
				}
			}
		}
	}
}

func (r *Registry) signalLoop(ctx context.Context, sigCh chan os.Signal) {
	defer signal.Stop(sigCh)
	for {
		select {
		case <-ctx.Done():
			return
		case <-sigCh:
			log.Printf("shmem-mcp: SIGHUP received; reloading keys.json")
			if err := r.Reload(); err != nil {
				log.Printf("shmem-mcp: SIGHUP reload failed: %v", err)
			}
		}
	}
}
