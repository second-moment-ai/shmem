// Package keysfile is the reference serverauth provider: a static
// keys.json mapping each bearer token to an identity, reloaded when the
// file changes.
//
// File shape:
//
//	{
//	  "hashed_keys": {
//	    "k_3f9a1c0d2e4b": {
//	      "sha256": "<hex SHA-256 of the token>",
//	      "user": "alice", "agent": "claude-code", "root": "/data/alice",
//	      "label": "laptop", "created": "2026-12-17T10:00:00Z",
//	      "expires": "2027-03-17T10:00:00Z"
//	    }
//	  },
//	  "keys": {
//	    "<token>": {"user": "bob"}
//	  }
//	}
//
// hashed_keys is the current format: the file holds only a SHA-256
// digest of each token, so a copy of the file (a backup, a leaked
// Secret) does not hand out working tokens. Issued tokens are 256-bit
// random values (see NewToken), so a plain SHA-256 is enough; a slow KDF
// buys nothing against a search space that size. A hand-picked token
// migrated from the plaintext format is only as strong as itself, which
// is why `shmem-mcp keys migrate` flags those for rotation.
// `shmem-mcp keys` issues, rotates and revokes them.
//
// keys is the original format, a plaintext token per entry. It is still
// honored so existing deployments keep working, but the server logs a
// warning while any remain; `shmem-mcp keys migrate` converts them.
// Keeping the two in separate fields is deliberate: an older shmem-mcp
// reading a migrated file finds no "keys" and refuses to start, instead
// of taking a stored digest for a token.
package keysfile

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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

// HashedEntry is a key stored by its digest, keyed in File.HashedKeys
// by a short public id that names it in `shmem-mcp keys` commands.
type HashedEntry struct {
	// SHA256 is the lowercase hex SHA-256 of the token (HashToken).
	SHA256 string `json:"sha256"`
	User   string `json:"user"`
	Agent  string `json:"agent,omitempty"`
	Root   string `json:"root,omitempty"`
	// Label is a free-form note for operators ("laptop", "ci").
	Label   string     `json:"label,omitempty"`
	Created *time.Time `json:"created,omitempty"`
	// Expires, when set, is when the key stops working.
	Expires *time.Time `json:"expires,omitempty"`
	// Revoked, when set, means the key no longer works. Revoked keys
	// stay in the file, so revoking a server's last key still reloads
	// (a file with no entries at all is treated as a bad edit and the
	// previous set is kept) and the file records what was revoked when.
	Revoked *time.Time `json:"revoked,omitempty"`
}

// Entry returns the identity the key maps to.
func (h HashedEntry) Entry() Entry {
	return Entry{User: h.User, Agent: h.Agent, Root: h.Root}
}

// Active reports whether the key works at now: not revoked, not expired.
func (h HashedEntry) Active(now time.Time) bool {
	return h.Revoked == nil && (h.Expires == nil || now.Before(*h.Expires))
}

// File is the on-disk format of keys.json.
type File struct {
	HashedKeys map[string]HashedEntry `json:"hashed_keys,omitempty"`
	// Keys holds plaintext tokens, the original format. Still honored;
	// see the package doc.
	Keys map[string]Entry `json:"keys,omitempty"`
}

// Accounts returns the identity of every key that is not revoked:
// plaintext keys, then hashed ones. Expired keys are included; their
// accounts still exist, they just can't authenticate.
func (f *File) Accounts() []Entry {
	out := make([]Entry, 0, len(f.Keys)+len(f.HashedKeys))
	for _, e := range f.Keys {
		out = append(out, e)
	}
	for _, h := range f.HashedKeys {
		if h.Revoked == nil {
			out = append(out, h.Entry())
		}
	}
	return out
}

// tokenPrefix marks shmem tokens, so secret scanners and people can
// recognise one.
const tokenPrefix = "shmem_"

// NewToken returns a fresh bearer token: tokenPrefix and 32 random
// bytes, base64url-encoded.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// Generated reports whether token has the shape NewToken gives: the
// prefix and 32 base64url-encoded bytes. Other tokens were chosen by
// hand and may be guessable, which a plain hash does not protect.
func Generated(token string) bool {
	rest, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	return err == nil && len(b) == 32
}

// NewID returns a fresh public key id.
func NewID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate key id: %w", err)
	}
	return "k_" + hex.EncodeToString(b), nil
}

// HashToken returns the value HashedEntry.SHA256 holds for token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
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
	if len(kf.Keys)+len(kf.HashedKeys) == 0 {
		return nil, fmt.Errorf("keys file %s has no keys", path)
	}
	for id, h := range kf.HashedKeys {
		// A malformed digest can never match, so a typo would quietly
		// lock its owner out; refuse the whole file instead, which keeps
		// the previous set on a reload and refuses requests at startup.
		if _, err := parseDigest(h.SHA256); err != nil {
			return nil, fmt.Errorf("keys file %s: hashed key %q: %w", path, id, err)
		}
	}
	return &kf, nil
}

func parseDigest(s string) ([sha256.Size]byte, error) {
	var d [sha256.Size]byte
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != sha256.Size {
		return d, fmt.Errorf("sha256 must be %d hex characters", 2*sha256.Size)
	}
	copy(d[:], b)
	return d, nil
}

// Save writes f to path atomically (a temp file in the same directory,
// renamed over path) with mode 0600, which is also the write the
// registry's mtime poller is built to notice.
func Save(path string, f *File) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".keys-*.json")
	if err != nil {
		return fmt.Errorf("write keys file: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("write keys file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write keys file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write keys file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write keys file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write keys file: %w", err)
	}
	return nil
}

// hashedKey is a HashedEntry with its digest decoded, as the registry
// holds it.
type hashedKey struct {
	digest [sha256.Size]byte
	entry  HashedEntry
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
	keys     map[string]Entry // plaintext (original format)
	hashed   []hashedKey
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

// Lookup checks whether token matches a known, usable key.
//
// Plaintext keys are compared with crypto/subtle.ConstantTimeCompare on
// the token bytes. Hashed keys are compared by digest: the token is
// hashed once and compared in constant time against every stored
// digest, with no early exit, so the time taken does not depend on
// which key (if any) matched. A revoked or expired key is a miss.
//
// Returns (Entry{}, false) on miss; the returned Entry is the
// stored value-copy so callers can keep reading after Lookup returns
// without holding the lock.
func (r *Registry) Lookup(token string) (Entry, bool) {
	tb := []byte(token)
	digest := sha256.Sum256(tb)
	now := nowFunc()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for k, e := range r.keys {
		if subtle.ConstantTimeCompare(tb, []byte(k)) == 1 {
			return e, true
		}
	}
	match := -1
	for i := range r.hashed {
		// Only the comparison runs over the secret; Active depends on
		// the entry, not the token. If a hand edit left the same digest
		// in two entries, a usable one wins whatever the map order.
		if subtle.ConstantTimeCompare(digest[:], r.hashed[i].digest[:]) == 1 && r.hashed[i].entry.Active(now) {
			match = i
		}
	}
	if match < 0 {
		return Entry{}, false
	}
	return r.hashed[match].entry.Entry(), true
}

// nowFunc is the clock for expiry checks; tests replace it.
var nowFunc = time.Now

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
	users := make(map[string]string, len(r.keys)+len(r.hashed))
	add := func(e Entry) {
		if e.User != "" && e.Root != "" {
			users[e.User] = e.Root
		}
	}
	for _, e := range r.keys {
		add(e)
	}
	for _, h := range r.hashed {
		if h.entry.Revoked == nil {
			add(h.entry.Entry())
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

// Count returns the number of currently loaded keys, revoked and
// expired ones included. Used by the startup log line and tests.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.keys) + len(r.hashed)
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
	if kf == nil || len(kf.Keys)+len(kf.HashedKeys) == 0 {
		// File momentarily absent or empty — keep the previous snapshot
		// rather than open the door wide. Load already errors on
		// a genuinely empty post-parse map; this guard is belt + braces
		// for a race where Stat sees a file that Open then misses.
		return fmt.Errorf("keys file has no keys (kept previous %d entries)", r.Count())
	}

	hashed := make([]hashedKey, 0, len(kf.HashedKeys))
	for _, h := range kf.HashedKeys {
		d, _ := parseDigest(h.SHA256) // Load validated every digest
		hashed = append(hashed, hashedKey{digest: d, entry: h})
	}
	n := len(kf.Keys) + len(hashed)

	r.mu.Lock()
	prev := len(r.keys) + len(r.hashed)
	r.keys = kf.Keys
	r.hashed = hashed
	r.mtime = fi.ModTime()
	hooks := r.onReload
	r.mu.Unlock()

	for _, fn := range hooks {
		fn()
	}

	if prev == 0 {
		log.Printf("shmem-mcp: keys.json loaded (%d entries)", n)
	} else if prev != n {
		log.Printf("shmem-mcp: keys.json reloaded (%d → %d entries)", prev, n)
	} else {
		log.Printf("shmem-mcp: keys.json reloaded (%d entries, count unchanged)", n)
	}
	if len(kf.Keys) > 0 {
		log.Printf("shmem-mcp: WARNING: keys.json holds %d plaintext token(s). They still work, but anyone who can read the file can use them; run `shmem-mcp keys migrate` to store them as hashes", len(kf.Keys))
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
