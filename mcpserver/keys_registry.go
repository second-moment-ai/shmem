package mcpserver

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// KeyRegistry holds the live token → identity map for the running
// shmem-mcp server, refreshed automatically when keys.json changes on
// disk.
//
// Before this type existed, shmem-mcp loaded keys.json once at startup
// (cmd/shmem-mcp/main.go + NewHTTPHandler) and baked the map into a
// closure. Token rotation required `systemctl restart shmem-mcp`, which
// dropped in-flight connections and was easy to forget — the 2026-05
// docs even claimed "reloads on each request", which was untrue and
// actively misled operators.
//
// Reload is triggered two ways:
//
//   - **mtime polling** every keyReloadInterval (2s). Cheap (one stat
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
type KeyRegistry struct {
	path string

	mu    sync.RWMutex
	keys  map[string]KeyEntry
	mtime time.Time
}

// keyReloadInterval is how often the registry stats keys.json to look
// for changes. Operator-tuned for "type the edit, wait for the prompt
// to come back" — not a high-frequency control loop. A var rather
// than a const so tests can shorten it; not exported because there's
// no production reason to tune it from the outside.
var keyReloadInterval = 2 * time.Second

// NewKeyRegistry loads keys.json from path and returns a registry. The
// caller should follow with a Watch call to enable auto-reload.
// Returns an error if the initial load fails so misconfig is loud at
// startup rather than silently leaving the server unauthed.
func NewKeyRegistry(path string) (*KeyRegistry, error) {
	r := &KeyRegistry{path: path}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// Lookup checks whether token matches a known key. Iterates the
// registry under RLock using crypto/subtle.ConstantTimeCompare on the
// per-key bytes — same threat model as the pre-reload NewMultiKeyVerifier
// (no early-out on prefix match across keys; the per-comparison
// constant-time guarantee is what the SDK contract asks for).
//
// Returns (KeyEntry{}, false) on miss; the returned KeyEntry is the
// stored value-copy so callers can keep reading after Lookup returns
// without holding the lock.
func (r *KeyRegistry) Lookup(token string) (KeyEntry, bool) {
	tb := []byte(token)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for k, e := range r.keys {
		if subtle.ConstantTimeCompare(tb, []byte(k)) == 1 {
			return e, true
		}
	}
	return KeyEntry{}, false
}

// Count returns the number of currently loaded keys. Used by the
// startup log line and tests.
func (r *KeyRegistry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.keys)
}

// Reload re-reads keys.json from disk and atomically swaps the
// in-memory map. Also updates the package-level userRegistry so
// cross-user project resolution (share_project, list_shared_projects,
// members_of_group, etc.) sees the new user → root mapping.
//
// Treats a missing or zero-entry file as a transient error rather than
// wiping the live keys — operators sometimes truncate the file briefly
// during a non-atomic edit, and we'd rather hold the last-good set
// than lock everyone out. Atomic-rename writes (the recommended
// pattern) never trip this case because os.Replace flips the visible
// file in one step.
func (r *KeyRegistry) Reload() error {
	fi, err := os.Stat(r.path)
	if err != nil {
		return fmt.Errorf("stat keys file: %w", err)
	}
	kf, err := LoadAPIKeys(r.path)
	if err != nil {
		return fmt.Errorf("load keys file: %w", err)
	}
	if kf == nil || len(kf.Keys) == 0 {
		// File momentarily absent or empty — keep the previous snapshot
		// rather than open the door wide. LoadAPIKeys already errors on
		// a genuinely empty post-parse map; this guard is belt + braces
		// for a race where Stat sees a file that Open then misses.
		return fmt.Errorf("keys file has no keys (kept previous %d entries)", r.Count())
	}

	// Build the user → root map for the userRegistry update before
	// taking the lock, so the lock window stays small.
	users := make(map[string]string, len(kf.Keys))
	for _, e := range kf.Keys {
		if e.User != "" && e.Root != "" {
			users[e.User] = e.Root
		}
	}

	r.mu.Lock()
	prev := len(r.keys)
	r.keys = kf.Keys
	r.mtime = fi.ModTime()
	r.mu.Unlock()

	// Update cross-user resolution. The userRegistry is the package-
	// level var server.go reads from; rebuilding it here keeps both
	// state surfaces in sync on every reload.
	rebuildUserRegistry(users)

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
func (r *KeyRegistry) Watch(ctx context.Context) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP)
	go r.pollLoop(ctx, keyReloadInterval)
	go r.signalLoop(ctx, sigCh)
}

func (r *KeyRegistry) pollLoop(ctx context.Context, interval time.Duration) {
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

func (r *KeyRegistry) signalLoop(ctx context.Context, sigCh chan os.Signal) {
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
