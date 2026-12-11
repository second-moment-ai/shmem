// Package serverauth defines how shmem-mcp's HTTP transports decide who
// a caller is. A Verifier turns a bearer token into an Identity; a
// Directory lists the accounts the server knows about, for cross-user
// resolution (sharing, group membership). Providers implement one or
// both: keysfile is the reference implementation, backed by a static
// keys.json.
//
// The package is importable from outside this module so a deployment
// can supply its own provider without forking the server.
package serverauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// Identity is the caller a verified token stands for.
type Identity struct {
	// User is the account identity. Every authorization decision,
	// including every share, is checked against it, and it is what
	// owner_user holds on hosted writes.
	User string
	// Agent is the caller's agent label (e.g. "claude-code"), stamped
	// on facts as caller_agent. Optional.
	Agent string
	// Root is the account's data root on a multi-tenant server. Empty
	// means the server's own root.
	Root string
}

// ErrInvalidToken is returned by a Verifier when the token is absent,
// unknown, or no longer valid, or when policy refuses its holder. The
// HTTP layer answers it with 401, which tells the client to sign in
// again. It is the MCP SDK's sentinel, so the SDK's middleware
// recognizes it.
var ErrInvalidToken = auth.ErrInvalidToken

// ErrUnavailable is returned by a Verifier that could not decide
// whether to accept a token because something it depends on failed: an
// unreachable identity provider, a database error. The HTTP layer
// answers it with 503, since signing in again would not help. Any error
// that is not ErrInvalidToken is treated the same way; this sentinel
// lets a verifier say so explicitly, and lets code that wraps a
// verifier tell the two apart.
var ErrUnavailable = errors.New("authentication temporarily unavailable")

// Refusal is a Verifier's answer for a caller whose token is good but
// who is not served right now: an account suspended for non-payment,
// say. The HTTP layer answers it with Status and a JSON body of Code and
// Message, which the caller is meant to read, in place of the 401 that
// tells a client to sign in again: signing in again would not help. It
// is not an ErrInvalidToken, and Chain stops at it.
type Refusal struct {
	// Status is the HTTP status, 400 to 599; anything else is answered
	// 403.
	Status int
	// Code is a stable word a client can act on, e.g. "billing_locked".
	Code string
	// Message is for the person; it must hold nothing secret.
	Message string
}

func (r *Refusal) Error() string { return "refused: " + r.Code + ": " + r.Message }

// write answers a request with the refusal.
func (r *Refusal) write(w http.ResponseWriter) {
	status := r.Status
	if status < 400 || status > 599 {
		status = http.StatusForbidden
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": r.Code, "message": r.Message})
}

// Verifier resolves a bearer token to an Identity. Implementations
// must return ErrInvalidToken (possibly wrapped) for a token they do
// not accept, and only for that: a failure to reach a verdict must not
// look like a refused token. They must be safe for concurrent use.
type Verifier interface {
	Verify(ctx context.Context, token string) (Identity, error)
}

// VerifierFunc adapts a function to a Verifier.
type VerifierFunc func(ctx context.Context, token string) (Identity, error)

// Verify calls f.
func (f VerifierFunc) Verify(ctx context.Context, token string) (Identity, error) {
	return f(ctx, token)
}

// Directory lists the accounts a server knows about, as account →
// data root. Implementations must be safe for concurrent use; the
// returned map is the caller's to keep.
type Directory interface {
	Users() map[string]string
}

// tokenLifetime is the expiration stamped on every TokenInfo. The SDK
// rejects an expired TokenInfo; a token is re-verified on every request,
// so this only needs to outlast the request.
const tokenLifetime = 24 * time.Hour

// TokenVerifier adapts v to the MCP SDK's TokenVerifier, logging every
// rejection (rate-limited) so a server that turns callers away leaves a
// trace, and every verification that could not complete, with its
// cause.
func TokenVerifier(v Verifier) auth.TokenVerifier {
	return func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		id, err := v.Verify(ctx, token)
		var refusal *Refusal
		if errors.Is(err, ErrInvalidToken) {
			logAuthFailure(r, token, err)
			return nil, err
		} else if errors.As(err, &refusal) {
			log.Printf("auth: %v", err)
			return nil, err
		} else if err != nil {
			log.Printf("auth: could not verify a token: %v", err)
			return nil, err
		}
		return &auth.TokenInfo{
			UserID:     id.User,
			Expiration: time.Now().Add(tokenLifetime),
			Extra: map[string]any{
				"caller_agent": id.Agent,
				"root":         id.Root,
			},
		}, nil
	}
}

// RequireBearerToken returns middleware that rejects requests whose
// bearer token v does not accept, and makes the verified identity
// available to handlers via IdentityFromTokenInfo. opts may be nil; an
// OAuth-capable server sets ResourceMetadataURL so a rejected client
// learns where to log in.
//
// A token v refuses (ErrInvalidToken) is answered 401 with the
// WWW-Authenticate challenge. Any other error means the server could
// not verify the token, and is answered 503 with Retry-After: a client
// must not take it as a reason to sign in again. Neither response body
// carries the verifier's error text, which is logged instead. A Refusal
// is answered as it says.
func RequireBearerToken(v Verifier, opts *auth.RequireBearerTokenOptions) func(http.Handler) http.Handler {
	verify := TokenVerifier(v)
	return func(next http.Handler) http.Handler {
		// The SDK's middleware stores the TokenInfo where the MCP
		// transports look for it, and writes the 401 challenge. It is
		// handed the verdict reached below rather than verifying again.
		sdk := auth.RequireBearerToken(func(ctx context.Context, _ string, _ *http.Request) (*auth.TokenInfo, error) {
			if info, ok := ctx.Value(verifiedKey{}).(*auth.TokenInfo); ok {
				return info, nil
			}
			return nil, ErrInvalidToken
		}, opts)(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The SDK answers a request without a bearer token itself.
			if f := strings.Fields(r.Header.Get("Authorization")); len(f) == 2 && strings.EqualFold(f[0], "bearer") {
				info, err := verify(r.Context(), f[1], r)
				var refusal *Refusal
				if errors.As(err, &refusal) {
					refusal.write(w)
					return
				}
				if err != nil && !errors.Is(err, ErrInvalidToken) {
					w.Header().Set("Retry-After", retryAfter)
					http.Error(w, ErrUnavailable.Error(), http.StatusServiceUnavailable)
					return
				}
				if err == nil {
					r = r.WithContext(context.WithValue(r.Context(), verifiedKey{}, info))
				}
			}
			sdk.ServeHTTP(w, r)
		})
	}
}

// verifiedKey carries a verified request's TokenInfo from
// RequireBearerToken to the SDK middleware it wraps.
type verifiedKey struct{}

// IdentityFromTokenInfo recovers the Identity that TokenVerifier
// stored. Returns the zero Identity if info is nil.
func IdentityFromTokenInfo(info *auth.TokenInfo) Identity {
	if info == nil {
		return Identity{}
	}
	id := Identity{User: info.UserID}
	id.Agent, _ = info.Extra["caller_agent"].(string)
	id.Root, _ = info.Extra["root"].(string)
	return id
}

// StaticKey returns a Verifier that accepts exactly one key, compared
// in constant time, and maps it to id. It backs the single shared
// SHMEM_API_KEY mode.
func StaticKey(key string, id Identity) Verifier {
	expected := []byte(key)
	return VerifierFunc(func(_ context.Context, token string) (Identity, error) {
		if subtle.ConstantTimeCompare(expected, []byte(token)) != 1 {
			return Identity{}, ErrInvalidToken
		}
		return id, nil
	})
}

// retryAfter is the Retry-After, in seconds, sent with a 503.
const retryAfter = "30"

// RequestAuthenticator authenticates an HTTP request by something other
// than a bearer token, such as a browser session cookie. A build passes
// one to the server for its HTTP API (/v1); MCP never consults it.
//
// ok is false when the request carries no credential of its kind, or
// one it refuses; the server then answers 401. A non-nil error means it
// could not decide (an unreachable identity provider), answered 503.
// Implementations must be safe for concurrent use.
type RequestAuthenticator interface {
	AuthenticateRequest(r *http.Request) (id Identity, ok bool, err error)
}
