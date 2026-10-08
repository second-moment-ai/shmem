package serverauth

import (
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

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
// where, and why: an absent token usually means a client that was never
// configured, while a wrong one means a key mismatch or something
// rewriting the header in flight. When the verifier says more than
// "invalid token" (an expired OIDC token, a forged signature, an
// unverified email), that reason is logged too; verifiers must keep
// tokens and personal data out of their error text.
func logAuthFailure(r *http.Request, token string, err error) {
	reason := "invalid token"
	if strings.TrimSpace(token) == "" {
		reason = "no bearer token"
	} else if err != nil && err != ErrInvalidToken {
		reason = err.Error()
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
