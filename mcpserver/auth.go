// Package mcpserver — multi-key authentication for HTTP transports.
package mcpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/second-moment-ai/shmem/internal/types"
)

// KeyEntry maps an API key to a caller identity and optional data root.
type KeyEntry struct {
	User  string `json:"user"`
	Agent string `json:"agent,omitempty"`
	Root  string `json:"root,omitempty"` // per-user data root (for hosted multi-tenant)
}

// KeysFile is the on-disk format for ~/.shmem/keys.json.
type KeysFile struct {
	Keys map[string]KeyEntry `json:"keys"`
}

// LoadAPIKeys reads a keys file from disk. Returns nil if the file doesn't exist.
func LoadAPIKeys(path string) (*KeysFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read keys file: %w", err)
	}

	var kf KeysFile
	if err := json.Unmarshal(data, &kf); err != nil {
		return nil, fmt.Errorf("parse keys file %s: %w", path, err)
	}
	if len(kf.Keys) == 0 {
		return nil, fmt.Errorf("keys file %s has no keys", path)
	}
	return &kf, nil
}

// authFailureLogger rate-limits the auth-rejection log so a client
// retrying in a loop can't fill a disk, while still guaranteeing the
// first failure of a run is recorded immediately — that first line is
// the whole point.
type authFailureLogger struct {
	mu         sync.Mutex
	lastLogged time.Time
	suppressed int
}

// authLogInterval is the floor between logged rejections. Chosen so a
// tight retry loop costs one line a minute, while the realistic case
// that motivated this — roughly one failed container start per week —
// logs every single occurrence.
const authLogInterval = time.Minute

var authFailures authFailureLogger

// logAuthFailure records a rejected credential. Without this a server
// can reject a client indefinitely and leave no trace: a beta user's
// containers were answered 401 at least fifteen times across eight
// weeks and `shmem-server.log` contained not one matching line, so a
// two-month memory outage looked exactly like an idle server.
//
// The token is never logged, not even truncated — a prefix is enough to
// confirm a guess. What an operator needs is that it happened, from
// where, and which of the two very different causes it was: an absent
// token usually means a client that was never configured, while a wrong
// one means a key mismatch or something rewriting the header in flight.
func logAuthFailure(r *http.Request, token string) {
	reason := "invalid token"
	if strings.TrimSpace(token) == "" {
		reason = "no bearer token"
	}

	peer, path := "unknown", "unknown"
	if r != nil {
		if r.RemoteAddr != "" {
			peer = r.RemoteAddr
		}
		if r.URL != nil {
			path = r.URL.Path
		}
	}

	authFailures.mu.Lock()
	defer authFailures.mu.Unlock()
	if !authFailures.lastLogged.IsZero() && time.Since(authFailures.lastLogged) < authLogInterval {
		authFailures.suppressed++
		return
	}
	if authFailures.suppressed > 0 {
		log.Printf("auth: rejected request from %s to %s (%s) [+%d similar suppressed]",
			peer, path, reason, authFailures.suppressed)
	} else {
		log.Printf("auth: rejected request from %s to %s (%s)", peer, path, reason)
	}
	authFailures.suppressed = 0
	authFailures.lastLogged = time.Now()
}

// NewMultiKeyVerifier returns a TokenVerifier that maps API keys to caller identities.
//
// Deprecated: takes a static map captured at construction time. Use
// NewRegistryVerifier instead, which routes through a KeyRegistry and
// picks up keys.json changes without a server restart. Kept for tests
// that want the old, no-reload semantics.
func NewMultiKeyVerifier(keys map[string]KeyEntry) auth.TokenVerifier {
	// Pre-compute byte slices for constant-time comparison
	type keyBytes struct {
		key   []byte
		entry KeyEntry
	}
	entries := make([]keyBytes, 0, len(keys))
	for k, v := range keys {
		entries = append(entries, keyBytes{key: []byte(k), entry: v})
	}

	return func(_ context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		tokenBytes := []byte(token)
		for _, e := range entries {
			if subtle.ConstantTimeCompare(tokenBytes, e.key) == 1 {
				return &auth.TokenInfo{
					UserID:     e.entry.User,
					Expiration: time.Now().Add(24 * time.Hour),
					Extra: map[string]any{
						"caller_agent": e.entry.Agent,
						"root":         e.entry.Root,
					},
				}, nil
			}
		}
		logAuthFailure(r, token)
		return nil, auth.ErrInvalidToken
	}
}

// NewRegistryVerifier returns a TokenVerifier backed by a live
// KeyRegistry. Each request routes through registry.Lookup, so a
// keys.json rotation that the registry has picked up (via its 2-second
// mtime poll or a SIGHUP) takes effect on the very next call — no
// restart, no closure capture of a stale map.
func NewRegistryVerifier(reg *KeyRegistry) auth.TokenVerifier {
	return func(_ context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		entry, ok := reg.Lookup(token)
		if !ok {
			logAuthFailure(r, token)
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{
			UserID:     entry.User,
			Expiration: time.Now().Add(24 * time.Hour),
			Extra: map[string]any{
				"caller_agent": entry.Agent,
				"root":         entry.Root,
			},
		}, nil
	}
}

// CallerFromTokenInfo extracts caller identity from an auth TokenInfo.
// Returns zero CallerIdentity if info is nil.
func CallerFromTokenInfo(info *auth.TokenInfo) types.CallerIdentity {
	if info == nil {
		return types.CallerIdentity{}
	}
	id := types.CallerIdentity{User: info.UserID}
	if agent, ok := info.Extra["caller_agent"].(string); ok {
		id.Agent = agent
	}
	return id
}

// RootFromTokenInfo extracts the per-user data root from an auth TokenInfo.
// Returns empty string if info is nil or no root is configured.
func RootFromTokenInfo(info *auth.TokenInfo) string {
	if info == nil {
		return ""
	}
	if root, ok := info.Extra["root"].(string); ok {
		return root
	}
	return ""
}
