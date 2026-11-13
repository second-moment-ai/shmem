// Package bearerauth accepts opaque bearer tokens, such as API keys,
// that an identity provider issues and validates: unlike an OIDC access
// token, the server can't check one itself, so it asks the provider
// who the token belongs to. A Provider adapts one identity provider's
// validation call; the Verifier maps the subject it names to an account,
// the same way OIDC sign-in does.
//
// It serves callers that never sign in through a browser, such as an
// app's agent runtime holding a short-lived key minted for one of the
// app's users.
package bearerauth

import (
	"context"
	"errors"
	"fmt"

	"github.com/second-moment-ai/shmem/serverauth"
)

// Subject is who a token belongs to, as the identity provider says.
type Subject struct {
	// ID is the provider's identifier for the subject, for logs.
	ID string
	// Email is the subject's email, which names its account.
	Email string
	// Agent is the caller's agent label, when the provider knows one.
	// Optional.
	Agent string
}

// Provider validates bearer tokens at one identity provider.
// Implementations must be safe for concurrent use.
type Provider interface {
	// Recognizes reports whether token has the shape of this
	// provider's tokens (a key prefix, say). It is checked before
	// Lookup, without I/O, so tokens that can't be this provider's
	// (OIDC access tokens, keys.json keys) never cost a call to it.
	Recognizes(token string) bool

	// Lookup returns the subject a token belongs to. It returns
	// serverauth.ErrInvalidToken (possibly wrapped) for a token the
	// provider refuses: unknown, expired, revoked, or not issued for
	// this server. Any other error means it could not decide, and
	// should wrap serverauth.ErrUnavailable.
	Lookup(ctx context.Context, token string) (Subject, error)
}

// Accounts maps a subject's email to an account, provisioning one on
// first sight if the implementation does that. accountdb.DB is the
// implementation shipped with shmem.
type Accounts interface {
	Resolve(ctx context.Context, email string) (serverauth.Identity, error)
}

// Verifier is a serverauth.Verifier for a Provider's tokens.
type Verifier struct {
	provider Provider
	accounts Accounts
}

var _ serverauth.Verifier = (*Verifier)(nil)

// New returns a Verifier that accepts p's tokens and resolves each to
// an account in accounts.
func New(p Provider, accounts Accounts) *Verifier {
	return &Verifier{provider: p, accounts: accounts}
}

// Verify implements serverauth.Verifier.
func (v *Verifier) Verify(ctx context.Context, token string) (serverauth.Identity, error) {
	if !v.provider.Recognizes(token) {
		return serverauth.Identity{}, serverauth.ErrInvalidToken
	}
	sub, err := v.provider.Lookup(ctx, token)
	if err != nil {
		if errors.Is(err, serverauth.ErrInvalidToken) {
			return serverauth.Identity{}, fmt.Errorf("bearer: %w", err)
		}
		if !errors.Is(err, serverauth.ErrUnavailable) {
			err = fmt.Errorf("%w: %w", serverauth.ErrUnavailable, err)
		}
		return serverauth.Identity{}, fmt.Errorf("bearer: lookup: %w", err)
	}
	if sub.Email == "" {
		return serverauth.Identity{}, fmt.Errorf("%w: bearer: subject %s has no email", serverauth.ErrInvalidToken, sub.ID)
	}
	id, err := v.accounts.Resolve(ctx, sub.Email)
	if err != nil {
		// The token is good; the server failed to map it to an account.
		if !errors.Is(err, serverauth.ErrInvalidToken) && !errors.Is(err, serverauth.ErrUnavailable) {
			err = fmt.Errorf("%w: %w", serverauth.ErrUnavailable, err)
		}
		return serverauth.Identity{}, fmt.Errorf("bearer: resolve account for %s: %w", sub.ID, err)
	}
	if sub.Agent != "" {
		id.Agent = sub.Agent
	}
	return id, nil
}
