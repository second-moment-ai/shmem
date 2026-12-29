package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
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
// is answered 503 and the client is not told to sign in again. One that
// is a *serverauth.Refusal is answered as it says: for a caller who is
// known but not served right now, and whom signing in again would not
// help.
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

	// The rest is optional, and the CLI shows only what a server sets:
	// it never claims anything about a server the server didn't say.
	// Each is plain text (CleanText), never a link the CLI opens.

	// Name is how the CLI names this server; empty means its host.
	Name string `json:"name,omitempty"`
	// AccessNote says who may sign in and how to get access, e.g. an
	// invite-only server's request-access link. The CLI prints it under
	// the sign-in link, and in place of a sign-in the provider refused.
	AccessNote string `json:"access_note,omitempty"`
	// ConnectorURL is the address to add as a connector in the Claude
	// app for this server's accounts; the CLI offers it after sign-in.
	ConnectorURL string `json:"connector_url,omitempty"`
	// CallbackPage is the URL of the page that shows a sign-in code to
	// paste back into a terminal with no browser (CallbackPath). Set
	// only when the CLI's client may redirect there.
	CallbackPage string `json:"callback_page,omitempty"`
	// AccountService is the URL of the service that knows which server
	// each account lives on, when the operator runs one
	// (Config.AccountService).
	AccountService string `json:"account_service,omitempty"`
	// Answers says the server answers its accounts' questions with its
	// own LLM (Display.Answers).
	Answers bool `json:"answers,omitempty"`
}

// Length caps for the server-supplied lines in CLIConfig.
const (
	MaxNameLen       = 64
	MaxAccessNoteLen = 300
	MaxURLLen        = 512
)

// CleanText makes a server-supplied line safe to print in a terminal:
// control and formatting characters (escape sequences, bidi overrides)
// are dropped, whitespace runs become one space, and the result is cut
// to max runes. Both sides apply it, so neither a misconfigured server
// nor a hostile one can paint the terminal.
func CleanText(s string, max int) string {
	var b strings.Builder
	space := false
	n := 0
	for _, r := range s {
		if n >= max {
			break
		}
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == utf8.RuneError:
			continue
		}
		if space {
			b.WriteByte(' ')
			n++
			space = false
			if n >= max {
				break
			}
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// CleanURL returns raw when it is an absolute http(s) URL with no
// credentials, at most MaxURLLen long, else "".
func CleanURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxURLLen || CleanText(raw, MaxURLLen) != raw {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return raw
}

// CLIConfig returns what the CLI needs to sign in to this server.
func (v *Verifier) CLIConfig() CLIConfig {
	p := v.cfg.provider()
	id := p.CLIClientID()
	if id == "" {
		id = v.ClientID()
	}
	u, _ := url.Parse(v.cfg.Resource) // validated in New
	c := CLIConfig{
		ClientID:     id,
		Logout:       (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: LogoutPath}).String(),
		Name:         CleanText(v.cfg.Display.Name, MaxNameLen),
		AccessNote:   CleanText(v.cfg.Display.AccessNote, MaxAccessNoteLen),
		ConnectorURL: CleanURL(v.cfg.Display.ConnectorURL),
		// Validated in New.
		AccountService: v.cfg.AccountService,
		Answers:        v.cfg.Display.Answers,
	}
	// The callback page is a redirect URI. The client metadata document
	// lists it, so a client that is that document may use it; a client
	// registered at the provider may only once the operator has
	// registered the page there too, and says so.
	if p.CLIClientID() == "" || v.cfg.Display.CallbackRegistered {
		c.CallbackPage = v.CallbackURL()
	}
	return c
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
