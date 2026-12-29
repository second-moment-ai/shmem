// Package oidcauth is a serverauth provider for OAuth 2.1 access tokens
// issued by an OpenID Connect provider. With it, shmem-mcp acts as the
// resource server in MCP's authorization flow: a separate authorization
// server (any OIDC provider, or a broker in front of a SAML IdP) runs
// the browser login and issues tokens, and shmem-mcp only validates
// them and maps the caller's verified email to an account.
//
// Validation, per the MCP resource-server requirements:
//   - signature against the issuer's JWKS (fetched and cached),
//   - issuer match,
//   - audience: the token's aud must name this server's MCP URL, the
//     resource the client asked for at login (RFC 8707),
//   - expiry.
//
// The email comes from the token's email claim when present, else
// from the issuer's userinfo endpoint (cached briefly). An email the
// provider marks unverified is refused, as is one outside
// AllowedDomains when that is set.
package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/second-moment-ai/shmem/serverauth"
)

// Config configures the verifier. OIDC is enabled iff Issuer is set.
type Config struct {
	// Issuer is the authorization server's issuer URL
	// (SHMEM_OAUTH_ISSUER). Discovery, JWKS and userinfo hang off it.
	Issuer string
	// Resource is this server's canonical MCP URL, e.g.
	// https://example.com/mcp. It is published in the Protected
	// Resource Metadata so clients can discover the issuer, and a
	// token's aud must name it. ConfigFromEnv derives it from
	// SHMEM_SERVER_DOMAIN.
	Resource string
	// Provider adapts sign-in to the identity provider's quirks. Nil
	// means Standard.
	Provider Provider
	// AllowedDomains, when non-empty, limits sign-in to verified emails
	// at these domains (SHMEM_OAUTH_ALLOWED_DOMAINS), lowercase. An
	// issuer can vouch for people this server isn't meant for: one that
	// serves several organizations, or one with open sign-up. Only an
	// exact domain matches; list subdomains separately.
	AllowedDomains []string
	// Display is what the server says about itself to the CLI at
	// sign-in (CLIConfig).
	Display Display
	// AccountService is the URL of the service that knows which server
	// each account lives on (SHMEM_AUTH_ACCOUNT_SERVICE), for an
	// operator who runs several servers. The server only publishes it
	// (CLIConfig). Empty means there is none: clients sign in here.
	AccountService string
}

// Display is what an operator tells people signing in to this server,
// through the CLI. Every field is optional.
type Display struct {
	// Name is the server's display name (SHMEM_AUTH_DISPLAY_NAME);
	// empty means its host.
	Name string
	// AccessNote says who may sign in and how to get access
	// (SHMEM_AUTH_ACCESS_NOTE).
	AccessNote string
	// ConnectorURL is the Claude app connector address for this
	// server's accounts (SHMEM_AUTH_CONNECTOR_URL).
	ConnectorURL string
	// CallbackRegistered says the callback page (CallbackPath) is a
	// registered redirect URI of the provider's own CLI client
	// (SHMEM_AUTH_CALLBACK_REGISTERED=1). Only a Provider with its own
	// CLIClientID needs it: the client metadata document lists the
	// page itself.
	CallbackRegistered bool
	// Answers says this server answers its accounts' questions with its
	// own LLM, at its operator's cost (SHMEM_AUTH_ANSWERS=1). Machines
	// that sign in then ask it, unless their owner chose an LLM.
	Answers bool
}

// DisplayFromEnv reads Display from the environment.
func DisplayFromEnv() Display {
	reg, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("SHMEM_AUTH_CALLBACK_REGISTERED")))
	answers, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("SHMEM_AUTH_ANSWERS")))
	return Display{
		Name:               os.Getenv("SHMEM_AUTH_DISPLAY_NAME"),
		AccessNote:         os.Getenv("SHMEM_AUTH_ACCESS_NOTE"),
		ConnectorURL:       os.Getenv("SHMEM_AUTH_CONNECTOR_URL"),
		CallbackRegistered: reg,
		Answers:            answers,
	}
}

func (c Config) provider() Provider {
	if c.Provider == nil {
		return Standard{}
	}
	return c.Provider
}

// ConfigFromEnv reads Config from the environment. ok is false when
// SHMEM_OAUTH_ISSUER is unset, meaning OIDC is off. A malformed
// SHMEM_SERVER_DOMAIN leaves Resource empty, which New reports.
func ConfigFromEnv() (cfg Config, ok bool) {
	cfg.Issuer = strings.TrimSpace(os.Getenv("SHMEM_OAUTH_ISSUER"))
	cfg.Resource, _ = PublicMCPURL(os.Getenv("SHMEM_SERVER_DOMAIN"))
	cfg.Display = DisplayFromEnv()
	cfg.AccountService = strings.TrimSpace(os.Getenv("SHMEM_AUTH_ACCOUNT_SERVICE"))
	if raw, set := os.LookupEnv("SHMEM_OAUTH_ALLOWED_DOMAINS"); set && strings.TrimSpace(raw) != AnyDomain {
		cfg.AllowedDomains = ParseDomains(raw)
		if cfg.AllowedDomains == nil {
			// Set but naming no domain (an empty template variable, a
			// stray ","). Dropping it would lift the limit the operator
			// asked for, so keep the raw value for validate to refuse.
			cfg.AllowedDomains = []string{strings.TrimSpace(raw)}
		}
	}
	return cfg, cfg.Issuer != ""
}

// AnyDomain, as the whole of SHMEM_OAUTH_ALLOWED_DOMAINS, allows every
// verified email: the same as leaving it unset, but said on purpose, for
// builds that require the variable to be set.
const AnyDomain = "*"

// ParseDomains splits a comma- or space-separated domain list, as in
// SHMEM_OAUTH_ALLOWED_DOMAINS, into lowercase domains. A leading "@"
// is dropped, so "@example.com" and "example.com" mean the same.
func ParseDomains(s string) []string {
	var out []string
	for _, d := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if d = strings.ToLower(strings.TrimPrefix(d, "@")); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// PublicMCPURL turns SHMEM_SERVER_DOMAIN into the server's MCP URL:
// "shmem.example.com" → "https://shmem.example.com/mcp". A value with a
// scheme keeps it, for local testing over plain HTTP
// ("http://localhost:8705" → "http://localhost:8705/mcp"). The server
// answers MCP on any path; /mcp is the path clients are given.
func PublicMCPURL(domain string) (string, error) {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		return "", fmt.Errorf("SHMEM_SERVER_DOMAIN is unset")
	}
	if !strings.Contains(domain, "://") {
		domain = "https://" + domain
	}
	u, err := url.Parse(domain)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("SHMEM_SERVER_DOMAIN must be a host like shmem.example.com, got %q", strings.TrimSpace(domain))
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/mcp"}).String(), nil
}

func (c Config) validate() error {
	if c.Issuer == "" {
		return fmt.Errorf("oidc: SHMEM_OAUTH_ISSUER is required")
	}
	if _, err := metadataURL(c.Resource); err != nil {
		return err
	}
	for _, d := range c.AllowedDomains {
		if !isDomain(d) {
			return fmt.Errorf("oidc: SHMEM_OAUTH_ALLOWED_DOMAINS: %q is not a lowercase domain like example.com (no wildcards)", d)
		}
	}
	if c.AccountService != "" && !isAccountService(c.AccountService) {
		// Dropping it would send clients here when the operator meant
		// them to ask the account service, so refuse the config.
		return fmt.Errorf("oidc: SHMEM_AUTH_ACCOUNT_SERVICE must be an https URL with no credentials, query or fragment (http only for a loopback host)")
	}
	return nil
}

// isAccountService reports whether raw may be published as the account
// service: clients send it a token, so it must be https, or http on a
// loopback host for development.
func isAccountService(raw string) bool {
	if CleanURL(raw) != raw {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// isDomain reports whether d is a lowercase hostname with at least two
// labels, each non-empty and made of a-z, 0-9 and "-".
func isDomain(d string) bool {
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || strings.Trim(l, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return false
		}
	}
	return true
}

// Accounts maps a verified email to a shmem identity, provisioning an
// account on first sight if the implementation does that.
// accountdb.DB is the implementation shipped with shmem.
type Accounts interface {
	Resolve(ctx context.Context, email string) (serverauth.Identity, error)
}

// Namer is implemented by Accounts that keep display names
// (accountdb.DB). The verifier sets the name from the provider's name
// claims whenever it sees one; an implementation should make setting an
// unchanged name cheap.
type Namer interface {
	SetName(user, name string) error
}

// Verifier validates OIDC access tokens. It is a serverauth.Verifier.
type Verifier struct {
	cfg      Config
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	userinfo *http.Client
	accounts Accounts
	emails   *emailCache
}

var _ serverauth.Verifier = (*Verifier)(nil)

// httpTimeout bounds every call to the issuer: discovery, JWKS
// fetches, and userinfo. A slow or silent issuer must cost a request a
// bounded wait, and must not hold the server's startup hostage.
const httpTimeout = 10 * time.Second

// New performs OIDC discovery against cfg.Issuer and returns a
// Verifier. Discovery happens here, not on the first request, so a
// misconfigured issuer fails at startup.
func New(ctx context.Context, cfg Config, accounts Accounts) (*Verifier, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	// go-oidc takes its HTTP client from the context. The provider keeps
	// this one for JWKS fetches; userinfo takes its client from each
	// call's context, so email passes v.userinfo there.
	ctx = oidc.ClientContext(ctx, &http.Client{Timeout: httpTimeout})
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery for %s: %w", cfg.Issuer, err)
	}
	return &Verifier{
		cfg:      cfg,
		provider: provider,
		// go-oidc's audience check is framed as a client ID; the value
		// here is the resource URL, so the check is done in Verify.
		verifier: provider.Verifier(&oidc.Config{SkipClientIDCheck: true}),
		userinfo: userinfoClient(http.DefaultTransport),
		accounts: accounts,
		emails:   newEmailCache(emailCacheTTL),
	}, nil
}

// userinfoClient returns the client for userinfo calls. A 5xx or 429
// answer is the issuer failing, not a judgment of the token, so it
// becomes a transport error; http.Client reports those, and timeouts, as
// *url.Error, which email treats as the issuer being unavailable.
func userinfoClient(base http.RoundTripper) *http.Client {
	return &http.Client{Timeout: httpTimeout, Transport: failOnServerError{base}}
}

type failOnServerError struct{ base http.RoundTripper }

func (t failOnServerError) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err == nil && (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) {
		resp.Body.Close()
		return nil, fmt.Errorf("issuer answered %s", resp.Status)
	}
	return resp, err
}

// Verify implements serverauth.Verifier.
func (v *Verifier) Verify(ctx context.Context, token string) (serverauth.Identity, error) {
	tok, err := v.verify(ctx, token)
	if err != nil {
		return serverauth.Identity{}, err
	}
	if tc, ok := v.cfg.provider().(TokenChecker); ok {
		c, err := claimsOf(tok)
		if err != nil {
			return serverauth.Identity{}, fmt.Errorf("%w: claims: %v", serverauth.ErrInvalidToken, err)
		}
		var refusal *serverauth.Refusal
		if err := tc.CheckToken(c); errors.Is(err, serverauth.ErrUnavailable) || errors.As(err, &refusal) {
			return serverauth.Identity{}, fmt.Errorf("oidc: check token for sub %s: %w", tok.Subject, err)
		} else if err != nil {
			return serverauth.Identity{}, fmt.Errorf("%w: sub %s: %v", serverauth.ErrInvalidToken, tok.Subject, err)
		}
	}
	email, name, err := v.email(ctx, tok, token)
	if err != nil {
		return serverauth.Identity{}, err
	}
	if !v.domainAllowed(email) {
		_, domain, _ := strings.Cut(email, "@")
		return serverauth.Identity{}, fmt.Errorf("%w: sub %s: email domain %s is not allowed on this server", serverauth.ErrInvalidToken, tok.Subject, domain)
	}
	id, err := v.accounts.Resolve(ctx, email)
	if err != nil {
		// The token is good; the server failed to map it to an account.
		if !errors.Is(err, serverauth.ErrInvalidToken) && !errors.Is(err, serverauth.ErrUnavailable) {
			err = fmt.Errorf("%w: %w", serverauth.ErrUnavailable, err)
		}
		return serverauth.Identity{}, fmt.Errorf("oidc: resolve account for sub %s: %w", tok.Subject, err)
	}
	if n, ok := v.accounts.(Namer); ok && name != "" {
		// A display name is advisory: failing to record it must not
		// turn away a caller the token already authenticated.
		if err := n.SetName(id.User, name); err != nil {
			log.Printf("oidc: set name for sub %s: %v", tok.Subject, err)
		}
	}
	return id, nil
}

// verify checks a token's signature, issuer, expiry and audience.
func (v *Verifier) verify(ctx context.Context, token string) (*oidc.IDToken, error) {
	tok, err := v.verifier.Verify(ctx, token)
	if err != nil {
		// Not a valid token from this issuer, or not a JWT at all (a
		// static key reaches here when it misses the keys.json set).
		// go-oidc's message names the failed check and never the token.
		return nil, fmt.Errorf("%w: %v", serverauth.ErrInvalidToken, err)
	}
	if v.audienceOK(tok.Audience) {
		return tok, nil
	}
	c, err := claimsOf(tok)
	if err != nil {
		return nil, fmt.Errorf("%w: claims: %v", serverauth.ErrInvalidToken, err)
	}
	if !v.cfg.provider().AcceptsToken(c) {
		return nil, fmt.Errorf("%w: audience %v not accepted", serverauth.ErrInvalidToken, tok.Audience)
	}
	return tok, nil
}

// claims verifies a token and returns the claims a Provider decides by.
func (v *Verifier) claims(ctx context.Context, token string) (Claims, error) {
	tok, err := v.verify(ctx, token)
	if err != nil {
		return Claims{}, err
	}
	return claimsOf(tok)
}

func claimsOf(tok *oidc.IDToken) (Claims, error) {
	var extra struct {
		ClientID  string `json:"client_id"`
		SessionID string `json:"sid"`
		// Raw, so an issuer whose org_id isn't a string fails no token:
		// only a Provider that reads OrgID can care what it holds.
		OrgID json.RawMessage `json:"org_id"`
	}
	if err := tok.Claims(&extra); err != nil {
		return Claims{}, err
	}
	var org string
	_ = json.Unmarshal(extra.OrgID, &org)
	return Claims{Subject: tok.Subject, Audience: tok.Audience, ClientID: extra.ClientID, SessionID: extra.SessionID, OrgID: org}, nil
}

// bearer returns the request's bearer token.
func bearer(r *http.Request) (string, bool) {
	f := strings.Fields(r.Header.Get("Authorization"))
	if len(f) != 2 || !strings.EqualFold(f[0], "Bearer") {
		return "", false
	}
	return f[1], true
}

// audienceOK reports whether the token was issued for this server: its
// aud names our MCP URL. Without the check, a token the same issuer
// minted for some other application would be accepted here.
func (v *Verifier) audienceOK(aud []string) bool {
	for _, got := range aud {
		if strings.TrimSuffix(got, "/") == v.cfg.Resource {
			return true
		}
	}
	return false
}

// domainAllowed reports whether a verified email may sign in here: any
// may when AllowedDomains is empty.
func (v *Verifier) domainAllowed(email string) bool {
	if len(v.cfg.AllowedDomains) == 0 {
		return true
	}
	_, domain, _ := strings.Cut(email, "@")
	return slices.Contains(v.cfg.AllowedDomains, strings.ToLower(domain))
}

// emailClaims are the claims read from either the access token or the
// userinfo response. EmailVerified is a pointer so "absent" is
// distinguishable from "false".
type emailClaims struct {
	Email         string    `json:"email"`
	EmailVerified *flexBool `json:"email_verified"`
	// The standard profile claims, for the account's display name.
	Name       looseString `json:"name"`
	GivenName  looseString `json:"given_name"`
	FamilyName looseString `json:"family_name"`
}

// looseString decodes a JSON string and ignores any other shape: a
// provider that sends a profile claim as an object or array must not
// fail the claim set, since a name is never required to sign in.
type looseString string

func (s *looseString) UnmarshalJSON(data []byte) error {
	var v string
	if json.Unmarshal(data, &v) == nil {
		*s = looseString(v)
	}
	return nil
}

// displayName is the person's name from the profile claims: name, else
// given and family names joined. Empty when the provider sent none.
func (c emailClaims) displayName() string {
	if n := strings.TrimSpace(string(c.Name)); n != "" {
		return n
	}
	return strings.TrimSpace(strings.TrimSpace(string(c.GivenName)) + " " + strings.TrimSpace(string(c.FamilyName)))
}

// flexBool decodes a JSON boolean, or a string "true"/"false": some
// providers send email_verified as a string, and a strict bool would
// fail the whole claim set for every token they issue.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	switch t := v.(type) {
	case bool:
		*b = flexBool(t)
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true":
			*b = true
		case "false":
			*b = false
		default:
			return fmt.Errorf("email_verified: unrecognized value %q", t)
		}
	default:
		return fmt.Errorf("email_verified: unexpected %T", v)
	}
	return nil
}

func (c emailClaims) check() (string, error) {
	email := strings.TrimSpace(c.Email)
	if email == "" {
		return "", nil
	}
	// An unverified email is trivially spoofable and must never reach
	// an account. One not marked either way is treated the same, since
	// an account (and with it, an existing user's memory) is bound by
	// email alone. The address itself stays out of the error, which
	// ends up in the server log.
	if c.EmailVerified == nil {
		return "", errNotMarkedVerified
	}
	if !bool(*c.EmailVerified) {
		return "", fmt.Errorf("%w: email not verified", serverauth.ErrInvalidToken)
	}
	if local, domain, ok := strings.Cut(email, "@"); !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return "", fmt.Errorf("%w: email claim is not an address", serverauth.ErrInvalidToken)
	}
	return email, nil
}

// errNotMarkedVerified is check's verdict on an email with no
// email_verified claim.
var errNotMarkedVerified = fmt.Errorf("%w: email not marked verified", serverauth.ErrInvalidToken)

// email returns the caller's verified email: from the token's claims,
// else from userinfo (some providers keep it out of access tokens). name
// is the display name from the same claims, empty when there is none; a
// token that carries the email is not followed to userinfo for a name.
func (v *Verifier) email(ctx context.Context, tok *oidc.IDToken, raw string) (email, name string, err error) {
	var claims emailClaims
	if err := tok.Claims(&claims); err != nil {
		return "", "", fmt.Errorf("%w: email claims: %v", serverauth.ErrInvalidToken, err)
	}
	// A token's email without email_verified may still be confirmed
	// by userinfo; anything else is final.
	if email, err := claims.check(); (err != nil && !errors.Is(err, errNotMarkedVerified)) || email != "" {
		return email, claims.displayName(), err
	}

	if e, ok := v.emails.get(tok.Subject); ok {
		return e.email, e.name, nil
	}
	ui, err := v.provider.UserInfo(oidc.ClientContext(ctx, v.userinfo), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: raw, TokenType: "Bearer"}))
	if errors.As(err, new(*url.Error)) {
		// The issuer couldn't be reached, timed out or failed (see
		// userinfoClient); any other answer is a refusal below.
		return "", "", fmt.Errorf("%w: userinfo for sub %s: %w", serverauth.ErrUnavailable, tok.Subject, err)
	} else if err != nil {
		return "", "", fmt.Errorf("%w: userinfo for sub %s: %v", serverauth.ErrInvalidToken, tok.Subject, err)
	}
	var uiClaims emailClaims
	if err := ui.Claims(&uiClaims); err != nil {
		return "", "", fmt.Errorf("%w: userinfo claims for sub %s: %v", serverauth.ErrInvalidToken, tok.Subject, err)
	}
	email, err = uiClaims.check()
	if err != nil {
		return "", "", err
	}
	if email == "" {
		return "", "", fmt.Errorf("%w: no email for sub %s in token or userinfo", serverauth.ErrInvalidToken, tok.Subject)
	}
	name = uiClaims.displayName()
	v.emails.put(tok.Subject, email, name)
	return email, name, nil
}

// BearerOptions returns the bearer middleware options that make a 401
// point clients at this server's Protected Resource Metadata.
func (v *Verifier) BearerOptions() *auth.RequireBearerTokenOptions {
	u, _ := metadataURL(v.cfg.Resource) // validated in New
	return &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: u,
		// Tolerance for clock drift between this server and the issuer.
		ClockSkew: time.Minute,
	}
}

// MetadataPaths are the paths the Protected Resource Metadata is served
// at. RFC 9728 §3 inserts the resource's path after the well-known
// segment (https://host/mcp → /.well-known/oauth-protected-resource/mcp);
// the bare path is served too for clients that don't.
func (v *Verifier) MetadataPaths() []string {
	paths := []string{"/.well-known/oauth-protected-resource"}
	if u, err := url.Parse(v.cfg.Resource); err == nil {
		if p := strings.Trim(u.Path, "/"); p != "" {
			paths = append(paths, "/.well-known/oauth-protected-resource/"+p)
		}
	}
	return paths
}

// MetadataHandler serves the Protected Resource Metadata (RFC 9728)
// document, which tells an MCP client where to log in. It must be
// reachable without authentication.
func (v *Verifier) MetadataHandler() http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               v.cfg.Resource,
		AuthorizationServers:   []string{v.cfg.Issuer},
		ScopesSupported:        []string{"openid", "email", "profile"},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "shmem",
	})
}

// LoopbackRedirect is the redirect URI the CLI's browser sign-in uses,
// on whatever port it listens on (RFC 8252 §7.3).
const LoopbackRedirect = "http://127.0.0.1/callback"

// ClientMetadataPath is where the server publishes the OAuth client
// metadata document for the shmem CLI.
const ClientMetadataPath = "/oauth/shmem-cli.json"

// ClientID is the OAuth client ID the shmem CLI signs in with: the URL
// of a client metadata document this server publishes
// (draft-ietf-oauth-client-id-metadata-document). The issuer fetches
// the document to learn about the client, so nobody registers a client
// or configures its ID. Each server is its own client.
func (v *Verifier) ClientID() string {
	u, _ := url.Parse(v.cfg.Resource) // validated in New
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: ClientMetadataPath}).String()
}

// ClientMetadataHandler serves the client metadata document at
// ClientID. It must be reachable without authentication, by the issuer.
func (v *Verifier) ClientMetadataHandler() http.Handler {
	doc, _ := json.Marshal(map[string]any{
		"client_id":   v.ClientID(),
		"client_name": "shmem",
		"client_uri":  "https://github.com/second-moment-ai/shmem",
		// The CLI signs in through the browser with a loopback redirect
		// (RFC 8252: any port on 127.0.0.1). It keeps no secret, and
		// stays signed in by refreshing the access token.
		"grant_types":    []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"},
		// Where no browser can reach this machine (over SSH, say), it
		// redirects to the callback page instead, which shows the code
		// to paste back.
		"redirect_uris":              []string{LoopbackRedirect, v.CallbackURL()},
		"token_endpoint_auth_method": "none",
		"scope":                      "openid email profile offline_access",
	})
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Write(doc)
	})
}

// metadataURL is the absolute URL of the Protected Resource Metadata
// for resource, per RFC 9728 §3.
func metadataURL(resource string) (string, error) {
	u, err := url.Parse(resource)
	if resource == "" || err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("oidc: SHMEM_SERVER_DOMAIN must be set to this server's public host (e.g. shmem.example.com)")
	}
	path := "/.well-known/oauth-protected-resource"
	if p := strings.Trim(u.Path, "/"); p != "" {
		path += "/" + p
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: path}).String(), nil
}

// emailCacheTTL bounds how long a subject → email lookup from userinfo
// is reused, keeping userinfo off the per-request path.
const emailCacheTTL = 5 * time.Minute

type emailCache struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[string]emailEntry
}

type emailEntry struct {
	email  string
	name   string
	expiry time.Time
}

func newEmailCache(ttl time.Duration) *emailCache {
	return &emailCache{ttl: ttl, m: make(map[string]emailEntry)}
}

func (c *emailCache) get(sub string) (emailEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[sub]
	if !ok {
		return emailEntry{}, false
	}
	if time.Now().After(e.expiry) {
		delete(c.m, sub)
		return emailEntry{}, false
	}
	return e, true
}

func (c *emailCache) put(sub, email, name string) {
	if sub == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[sub] = emailEntry{email: email, name: name, expiry: time.Now().Add(c.ttl)}
}
