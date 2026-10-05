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
	"net/http"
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
// unknown, or no longer valid. The HTTP layer answers it with 401. It
// is the MCP SDK's sentinel, so the SDK's middleware recognizes it.
var ErrInvalidToken = auth.ErrInvalidToken

// Verifier resolves a bearer token to an Identity. Implementations
// must return ErrInvalidToken (possibly wrapped) for a token they do
// not accept, and must be safe for concurrent use.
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
// trace.
func TokenVerifier(v Verifier) auth.TokenVerifier {
	return func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		id, err := v.Verify(ctx, token)
		if err != nil {
			logAuthFailure(r, token, err)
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
func RequireBearerToken(v Verifier, opts *auth.RequireBearerTokenOptions) func(http.Handler) http.Handler {
	return auth.RequireBearerToken(TokenVerifier(v), opts)
}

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
