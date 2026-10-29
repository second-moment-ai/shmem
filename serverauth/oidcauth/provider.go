package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// Provider adapts sign-in to one identity provider's behavior where it
// departs from the standards the Verifier otherwise follows. Every
// method has a standard answer (see Standard); a provider overrides
// only what its identity provider does differently.
type Provider interface {
	// AcceptsToken reports whether a token whose audience doesn't name
	// this server's resource URL was still issued for this server. A
	// provider that ignores RFC 8707 resource indicators in some flow
	// recognizes its tokens by other claims here.
	AcceptsToken(c Claims) bool

	// CLIClientID is the OAuth client ID the shmem CLI signs in as.
	// Empty means the URL of the client metadata document the server
	// publishes (ClientMetadataPath).
	CLIClientID() string

	// EndSession ends, at the identity provider, the sign-in session a
	// verified token belongs to: `shmem logout` asks the server to do
	// this, since ending a session can take a credential only the
	// server holds. ErrNotSupported when the provider offers no way.
	EndSession(ctx context.Context, c Claims) error
}

// TokenChecker is an optional Provider method set. A Provider that
// implements it is asked about every token that passes the standard
// checks, before the caller's account is resolved, and refuses one by
// returning an error: a token for an organization this server doesn't
// serve, say, or one whose holder has since lost access. Logout doesn't
// consult it, so a refused token can still end its session.
//
// An error is a refusal, answered 401, unless it wraps
// serverauth.ErrUnavailable: a check that could not complete (a lookup
// at the identity provider failed, say) must wrap it, so the request
// is answered 503 and the client is not told to sign in again.
type TokenChecker interface {
	CheckToken(c Claims) error
}

// ErrNotSupported is EndSession's answer when the identity provider
// can't end a session on the server's request.
var ErrNotSupported = errors.New("not supported by this identity provider")

// Claims are the token claims a Provider decides by.
type Claims struct {
	Subject   string
	Audience  []string
	ClientID  string // client_id: the client the token was issued to
	SessionID string // sid: the provider's sign-in session
	OrgID     string // org_id: the organization signed in to, where the provider has them
}

// Standard is the Provider for an identity provider that follows the
// standards: tokens name this server's resource URL, the CLI's client
// ID is the client metadata document, and the CLI ends its own session
// (by RFC 7009 revocation, where the provider offers it).
type Standard struct{}

func (Standard) AcceptsToken(Claims) bool                 { return false }
func (Standard) CLIClientID() string                      { return "" }
func (Standard) EndSession(context.Context, Claims) error { return ErrNotSupported }

var _ Provider = Standard{}

// CLIConfigPath is where the server tells the shmem CLI how to sign in
// to it: which client ID to use, and where to end a session.
const CLIConfigPath = "/auth/cli"

// LogoutPath is the endpoint the CLI calls to end its session at the
// identity provider (Provider.EndSession).
const LogoutPath = "/auth/logout"

// CLIConfig is the document served at CLIConfigPath.
type CLIConfig struct {
	ClientID string `json:"client_id"`
	// Logout is the URL of the server's logout endpoint.
	Logout string `json:"logout_endpoint"`
}

// CLIConfig returns what the CLI needs to sign in to this server.
func (v *Verifier) CLIConfig() CLIConfig {
	id := v.cfg.provider().CLIClientID()
	if id == "" {
		id = v.ClientID()
	}
	u, _ := url.Parse(v.cfg.Resource) // validated in New
	return CLIConfig{
		ClientID: id,
		Logout:   (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: LogoutPath}).String(),
	}
}

// CLIConfigHandler serves CLIConfig, publicly: the CLI reads it before
// it has signed in.
func (v *Verifier) CLIConfigHandler() http.Handler {
	doc, _ := json.Marshal(v.CLIConfig())
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(doc)
	})
}

// LogoutHandler ends the presented token's sign-in session at the
// identity provider. It authenticates the token itself, as one this
// issuer minted for this server (not by account, so a token whose
// account can't be resolved can still end its session), and answers
// 204 when the session ended, 501 when the provider can't end one.
func (v *Verifier) LogoutHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearer(r)
		if !ok {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		c, err := v.claims(r.Context(), token)
		if err != nil {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		switch err := v.cfg.provider().EndSession(r.Context(), c); {
		case errors.Is(err, ErrNotSupported):
			http.Error(w, "this identity provider can't end sessions on request", http.StatusNotImplemented)
		case err != nil:
			http.Error(w, "could not end the session", http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
}
