// Package login is the client side of signing a device in to a shmem
// server: discover how the server wants to be signed in to, run the
// OAuth device authorization grant (RFC 8628) with its identity
// provider, and keep the resulting session alive by refreshing it.
//
// The server never issues credentials of its own. The device holds the
// provider's refresh token and presents short-lived access tokens, so
// ending a session at the provider (sign-out, expiry, deactivating the
// account) ends this device's access too.
//
// Discovery is standards-only: the server's Protected Resource Metadata
// (RFC 9728) names the authorization server, whose metadata names the
// device and token endpoints. The client ID is the URL of the client
// metadata document the server publishes, so nothing is configured on
// the client.
package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// DefaultServer is the hosted shmem server's MCP URL.
const DefaultServer = "https://shmem.secondmoment.ai/mcp"

var (
	// ErrNoSignIn means the server doesn't offer sign-in (no OAuth
	// metadata); it takes tokens issued out of band, if any.
	ErrNoSignIn = errors.New("this server doesn't offer sign-in; ask its operator for a token and use --token")
	// ErrNoSignInFlow means the server's identity provider offers
	// neither browser nor device sign-in.
	ErrNoSignInFlow = errors.New("this server's identity provider offers no sign-in flow shmem supports")
	// ErrNoDeviceGrant means the identity provider can't sign in a
	// device that has no browser of its own (--device).
	ErrNoDeviceGrant = errors.New("this server's identity provider doesn't support device sign-in; sign in without --device")
	// ErrNoBrowserFlow means the identity provider offers only device
	// sign-in.
	ErrNoBrowserFlow = errors.New("this server's identity provider doesn't support browser sign-in; use --device")
	// ErrNoRefresh means the identity provider signed the device in
	// but issued no refresh token, so the sign-in would lapse within
	// minutes.
	ErrNoRefresh = errors.New("this server's identity provider issued no refresh token, so shmem can't stay signed in")
	// ErrSessionEnded means the provider refused a refresh: the
	// session expired or was revoked, or the account was deactivated.
	ErrSessionEnded = errors.New("the sign-in session has ended")
)

// Plan is what a client needs to sign a device in to one server.
type Plan struct {
	MCPURL        string // the server's MCP endpoint
	Origin        string // scheme://host of the server
	Issuer        string
	AuthURL       string // authorization endpoint, for browser sign-in; empty when unsupported
	DeviceAuthURL string // device authorization endpoint; empty when unsupported
	TokenURL      string
	RevokeURL     string // empty when the provider has no revocation endpoint
	ClientID      string
	LogoutURL     string // the server's logout endpoint (oidcauth.LogoutPath); empty when it has none
	Scopes        []string
}

// httpTimeout bounds each discovery and API call.
const httpTimeout = 15 * time.Second

// client is the HTTP client for every sign-in call. It follows no
// redirects: Go re-sends a POST body on a 307 or 308, which would hand
// a refresh token to wherever a token endpoint pointed.
func client(hc *http.Client) *http.Client {
	if hc != nil {
		return hc
	}
	return &http.Client{
		Timeout:       httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Origin returns scheme://host of a server URL. Sign-in sends
// credentials, so the URL must be https, except on a loopback host.
func Origin(serverURL string) (string, error) {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("server URL must look like https://host/mcp, got %q", serverURL)
	}
	if u.Scheme == "http" && !loopback(u.Hostname()) {
		return "", fmt.Errorf("sign-in needs https: %q", serverURL)
	}
	return u.Scheme + "://" + u.Host, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// secureEndpoint checks a URL taken from metadata before credentials
// are sent to it: absolute, and https unless on a loopback host.
func secureEndpoint(what, raw string) error {
	if _, err := Origin(raw); err != nil {
		return fmt.Errorf("the identity provider's %s is unusable: %w", what, err)
	}
	return nil
}

// Discover finds how to sign in to the server at mcpURL.
func Discover(ctx context.Context, hc *http.Client, mcpURL string) (*Plan, error) {
	hc = client(hc)
	origin, err := Origin(mcpURL)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(mcpURL)

	// RFC 9728 §3: the well-known path takes the resource's path as a
	// suffix; some servers serve only the bare path.
	candidates := []string{origin + "/.well-known/oauth-protected-resource"}
	if p := strings.Trim(u.Path, "/"); p != "" {
		candidates = append([]string{candidates[0] + "/" + p}, candidates...)
	}
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	found := false
	for _, c := range candidates {
		ok, err := getJSON(ctx, hc, c, &prm)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", c, err)
		}
		if ok && len(prm.AuthorizationServers) > 0 {
			found = true
			break
		}
	}
	if !found {
		return nil, ErrNoSignIn
	}
	// The server names its own resource URL, which is what tokens must
	// be issued for and where its client ID lives. It must be on the
	// host asked about (RFC 9728 §3.3); a URL typed without /mcp or
	// with a trailing slash resolves to it.
	resource := mcpURL
	if prm.Resource != "" {
		ro, err := Origin(prm.Resource)
		if err != nil {
			return nil, fmt.Errorf("the server's metadata names an unusable resource: %w", err)
		}
		if ro != origin {
			return nil, fmt.Errorf("%s says its address is %s; sign in with --remote %s", mcpURL, prm.Resource, prm.Resource)
		}
		resource = prm.Resource
	}
	issuer := strings.TrimSuffix(prm.AuthorizationServers[0], "/")
	if err := secureEndpoint("issuer", issuer); err != nil {
		return nil, err
	}

	var as struct {
		Issuer                      string   `json:"issuer"`
		AuthorizationEndpoint       string   `json:"authorization_endpoint"`
		DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint"`
		TokenEndpoint               string   `json:"token_endpoint"`
		RevocationEndpoint          string   `json:"revocation_endpoint"`
		ScopesSupported             []string `json:"scopes_supported"`
	}
	found = false
	for _, wk := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
		ok, err := getJSON(ctx, hc, issuer+wk, &as)
		if err != nil {
			return nil, fmt.Errorf("reading %s metadata: %w", issuer, err)
		}
		if ok {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("the identity provider %s publishes no metadata", issuer)
	}
	if strings.TrimSuffix(as.Issuer, "/") != issuer {
		return nil, fmt.Errorf("identity provider metadata names issuer %q, expected %q", as.Issuer, issuer)
	}
	if as.TokenEndpoint == "" || (as.AuthorizationEndpoint == "" && as.DeviceAuthorizationEndpoint == "") {
		return nil, ErrNoSignInFlow
	}
	for what, ep := range map[string]string{
		"token endpoint":         as.TokenEndpoint,
		"authorization endpoint": as.AuthorizationEndpoint,
		"device endpoint":        as.DeviceAuthorizationEndpoint,
		"revocation endpoint":    as.RevocationEndpoint,
	} {
		if ep == "" {
			continue
		}
		if err := secureEndpoint(what, ep); err != nil {
			return nil, err
		}
	}

	// The server says which client to sign in as and where to log out
	// (oidcauth.CLIConfigPath). A server without that document gets the
	// standard client: its client metadata document.
	clientID, logoutURL := origin+oidcauth.ClientMetadataPath, ""
	var cli oidcauth.CLIConfig
	// It is optional, so failing to read it (a server error, a timeout)
	// falls back to the standard client rather than failing sign-in.
	if ok, err := getJSON(ctx, hc, origin+oidcauth.CLIConfigPath, &cli); err == nil && ok {
		if cli.ClientID != "" {
			clientID = cli.ClientID
		}
		// The logout endpoint gets this machine's token, so it must be
		// the server's own.
		if cli.Logout != "" {
			if lo, err := Origin(cli.Logout); err != nil || lo != origin {
				return nil, fmt.Errorf("the server's sign-in config names a logout endpoint on another host: %q", cli.Logout)
			}
			logoutURL = cli.Logout
		}
	}

	scopes := []string{"openid", "email", "profile"}
	// Some providers issue a refresh token only when asked for
	// offline_access; asking one that doesn't list it can fail the
	// sign-in outright.
	for _, sc := range as.ScopesSupported {
		if sc == "offline_access" {
			scopes = append(scopes, sc)
		}
	}
	return &Plan{
		MCPURL:        resource,
		Origin:        origin,
		Issuer:        issuer,
		AuthURL:       as.AuthorizationEndpoint,
		DeviceAuthURL: as.DeviceAuthorizationEndpoint,
		TokenURL:      as.TokenEndpoint,
		RevokeURL:     as.RevocationEndpoint,
		ClientID:      clientID,
		LogoutURL:     logoutURL,
		Scopes:        scopes,
	}, nil
}

// Prompt is what the person must do to approve the sign-in.
type Prompt struct {
	URL         string // where to go
	Code        string // what to enter there
	URLWithCode string // URL with the code filled in, when the provider offers one
	Expires     time.Time
}

// SignInDevice runs the device authorization grant (RFC 8628), for a
// machine with no browser of its own: it asks the provider for a code,
// hands it to show, and polls until the person approves it elsewhere,
// denies it, or it expires. The tokens are requested for the server's
// MCP URL, so the server accepts them. ErrNoRefresh when the provider
// issues no refresh token.
func (p *Plan) SignInDevice(ctx context.Context, hc *http.Client, show func(Prompt)) (*Grant, error) {
	if p.DeviceAuthURL == "" {
		return nil, ErrNoDeviceGrant
	}
	cfg := p.oauthConfig("")
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client(hc))
	resource := oauth2.SetAuthURLParam("resource", p.MCPURL)
	da, err := cfg.DeviceAuth(ctx, resource)
	if err != nil {
		return nil, fmt.Errorf("starting sign-in: %w", err)
	}
	if da.Interval < 0 {
		da.Interval = 0 // the library's default; a negative one panics it
	}
	show(Prompt{URL: da.VerificationURI, Code: da.UserCode, URLWithCode: da.VerificationURIComplete, Expires: da.Expiry})
	tok, err := cfg.DeviceAccessToken(ctx, da, resource)
	if err != nil {
		return nil, fmt.Errorf("sign-in did not complete: %w", err)
	}
	return grantOf(tok)
}

// browserWait bounds how long browser sign-in waits for the person.
const browserWait = 10 * time.Minute

// SignInBrowser runs the authorization-code grant with PKCE through the
// browser, to a redirect on a loopback port this process listens on
// (RFC 8252). open launches the browser at the sign-in URL; show prints
// the URL too, for when no browser opens.
func (p *Plan) SignInBrowser(ctx context.Context, hc *http.Client, open func(string) error, show func(string)) (*Grant, error) {
	if p.AuthURL == "" {
		return nil, ErrNoBrowserFlow
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listening for the sign-in redirect: %w", err)
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	cfg := p.oauthConfig(redirect)
	verifier := oauth2.GenerateVerifier()
	state := oauth2.GenerateVerifier()
	resource := oauth2.SetAuthURLParam("resource", p.MCPURL)
	authURL := cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), resource)

	type result struct {
		code string
		err  error
	}
	got := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		var res result
		switch {
		case q.Get("state") != state:
			// Not this sign-in's redirect: ignore it, keep waiting.
			http.Error(w, "unexpected sign-in response", http.StatusBadRequest)
			return
		case q.Get("error") != "":
			res.err = fmt.Errorf("sign-in failed: %s %s", q.Get("error"), q.Get("error_description"))
		case q.Get("code") == "":
			res.err = errors.New("sign-in failed: no authorization code")
		default:
			res.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if res.err != nil {
			fmt.Fprint(w, callbackPage("Sign-in failed", "Return to your terminal for details."))
		} else {
			fmt.Fprint(w, callbackPage("Signed in to shmem", "You can close this tab and return to your terminal."))
		}
		select {
		case got <- res:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	show(authURL)
	_ = open(authURL) // best effort; the URL is printed

	wait, cancel := context.WithTimeout(ctx, browserWait)
	defer cancel()
	var res result
	select {
	case res = <-got:
	case <-wait.Done():
		return nil, fmt.Errorf("sign-in did not complete: %w", wait.Err())
	}
	if res.err != nil {
		return nil, res.err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client(hc))
	tok, err := cfg.Exchange(ctx, res.code, oauth2.VerifierOption(verifier), resource)
	if err != nil {
		return nil, fmt.Errorf("completing sign-in: %w", err)
	}
	return grantOf(tok)
}

func callbackPage(title, body string) string {
	return `<!doctype html><meta charset="utf-8"><title>` + title + `</title>` +
		`<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem">` +
		`<h1 style="font-size:1.4rem">` + title + `</h1><p>` + body + `</p></body>`
}

func (p *Plan) oauthConfig(redirect string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:    p.ClientID,
		Scopes:      p.Scopes,
		RedirectURL: redirect,
		Endpoint: oauth2.Endpoint{
			AuthURL:       p.AuthURL,
			DeviceAuthURL: p.DeviceAuthURL,
			TokenURL:      p.TokenURL,
			AuthStyle:     oauth2.AuthStyleInParams,
		},
	}
}

func grantOf(tok *oauth2.Token) (*Grant, error) {
	if tok.RefreshToken == "" {
		return nil, ErrNoRefresh
	}
	return &Grant{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, Expiry: clampExpiry(tok.Expiry)}, nil
}

// Logout asks the server to end the session accessToken belongs to, at
// its identity provider (oidcauth.LogoutPath). ErrNotSupported when the
// server or its provider can't.
func Logout(ctx context.Context, hc *http.Client, logoutURL, accessToken string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, logoutURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := client(hc).Do(req)
	if err != nil {
		return fmt.Errorf("ending the session: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotImplemented, http.StatusNotFound, http.StatusMethodNotAllowed:
		return ErrNotSupported
	default:
		return fmt.Errorf("ending the session: %s", statusError(resp))
	}
}

// ErrNotSupported means the server can't end sessions on request.
var ErrNotSupported = errors.New("the server can't end sessions on request")

// Grant is the result of a sign-in or a refresh.
type Grant struct {
	AccessToken  string
	RefreshToken string // empty when the provider keeps the old one
	Expiry       time.Time
}

// defaultTTL is assumed for an access token whose response gives no
// lifetime: short, so the client refreshes rather than presents a token
// the server has stopped accepting.
const defaultTTL = 5 * time.Minute

// Refresh trades a refresh token for a new access token at tokenURL
// (RFC 6749 §6), naming resource (RFC 8707) so the new token is issued
// for the same server. ErrSessionEnded when the provider refuses the
// refresh token: the session expired, or the account was deactivated.
func Refresh(ctx context.Context, hc *http.Client, tokenURL, clientID, resource, refreshToken string) (*Grant, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	}
	if resource != "" {
		form.Set("resource", resource)
	}
	resp, err := postForm(ctx, hc, tokenURL, form)
	if err != nil {
		return nil, fmt.Errorf("refreshing sign-in: %w", err)
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = json.Unmarshal(raw, &body)
	if resp.StatusCode != http.StatusOK {
		if body.Error == "invalid_grant" {
			return nil, ErrSessionEnded
		}
		return nil, fmt.Errorf("refreshing sign-in: %s", statusText(resp, raw))
	}
	if body.AccessToken == "" {
		return nil, fmt.Errorf("refreshing sign-in: response has no access token")
	}
	return &Grant{AccessToken: body.AccessToken, RefreshToken: body.RefreshToken, Expiry: expiry(body.ExpiresIn)}, nil
}

// Revoke revokes a refresh token at the provider's revocation endpoint
// (RFC 7009), ending the session it belongs to. Best effort by nature:
// providers answer 200 even for tokens they don't know.
func Revoke(ctx context.Context, hc *http.Client, revokeURL, clientID, refreshToken string) error {
	resp, err := postForm(ctx, hc, revokeURL, url.Values{
		"token":           {refreshToken},
		"token_type_hint": {"refresh_token"},
		"client_id":       {clientID},
	})
	if err != nil {
		return fmt.Errorf("ending the session: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("ending the session: %s", statusText(resp, raw))
	}
	return nil
}

func postForm(ctx context.Context, hc *http.Client, endpoint string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return client(hc).Do(req)
}

// maxTTL caps how long an access token is trusted before renewing, so
// an absurd expires_in can't overflow or pin a token.
const maxTTL = 24 * time.Hour

func expiry(expiresIn int64) time.Time {
	if expiresIn <= 0 {
		return time.Now().Add(defaultTTL)
	}
	if expiresIn > int64(maxTTL/time.Second) {
		return time.Now().Add(maxTTL)
	}
	return time.Now().Add(time.Duration(expiresIn) * time.Second)
}

func clampExpiry(t time.Time) time.Time {
	now := time.Now()
	switch {
	case t.IsZero():
		return now.Add(defaultTTL)
	case t.After(now.Add(maxTTL)):
		return now.Add(maxTTL)
	}
	return t
}

// getJSON GETs url into v. ok is false on 404 (nothing there).
func getJSON(ctx context.Context, hc *http.Client, url string, v any) (ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized:
		// A server without OAuth answers the well-known path with 404,
		// or with its auth wall.
		return false, nil
	case resp.StatusCode != http.StatusOK:
		return false, errors.New(statusError(resp))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v); err != nil {
		return false, fmt.Errorf("unreadable JSON: %w", err)
	}
	return true, nil
}

func statusError(resp *http.Response) string {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return statusText(resp, msg)
}

func statusText(resp *http.Response, msg []byte) string {
	if len(msg) > 512 {
		msg = msg[:512]
	}
	if m := strings.TrimSpace(string(msg)); m != "" {
		return fmt.Sprintf("%s: %s", resp.Status, m)
	}
	return resp.Status
}
