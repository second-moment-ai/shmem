package login

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

// stub serves fixed JSON documents by path; anything else is 404.
func stub(t *testing.T, docs func(base string) map[string]any) string {
	t.Helper()
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		doc, ok := docs(base)[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	base = srv.URL
	return base
}

func TestDiscover(t *testing.T) {
	base := stub(t, func(b string) map[string]any {
		return map[string]any{
			"/.well-known/oauth-protected-resource/mcp": map[string]any{"authorization_servers": []string{b + "/idp"}},
			"/idp/.well-known/oauth-authorization-server": map[string]any{
				"issuer":                 b + "/idp",
				"authorization_endpoint": b + "/idp/authorize",
				"token_endpoint":         b + "/idp/token",
				"revocation_endpoint":    b + "/idp/revoke",
				"scopes_supported":       []string{"openid", "email", "offline_access"},
			},
		}
	})
	p, err := Discover(context.Background(), nil, base+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	want := Plan{MCPURL: base + "/mcp", Origin: base, Issuer: base + "/idp",
		AuthURL: base + "/idp/authorize", TokenURL: base + "/idp/token", RevokeURL: base + "/idp/revoke",
		ClientID: base + "/oauth/shmem-cli.json", Scopes: []string{"openid", "email", "profile", "offline_access"}}
	if !reflect.DeepEqual(*p, want) {
		t.Errorf("Discover = %+v\nwant       %+v", *p, want)
	}
}

func TestDiscover_Failures(t *testing.T) {
	for name, tc := range map[string]struct {
		docs func(b string) map[string]any
		want error
	}{
		"no resource metadata": {func(string) map[string]any { return nil }, ErrNoSignIn},
		"no sign-in endpoint": {func(b string) map[string]any {
			return map[string]any{
				"/.well-known/oauth-protected-resource": map[string]any{"authorization_servers": []string{b}},
				"/.well-known/openid-configuration":     map[string]any{"issuer": b, "token_endpoint": b + "/token"},
			}
		}, ErrNoSignInFlow},
	} {
		base := stub(t, tc.docs)
		if _, err := Discover(context.Background(), nil, base+"/mcp"); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}

	// Metadata that names a different issuer than the one asked about
	// is refused: a server must not steer sign-in to another provider.
	base := stub(t, func(b string) map[string]any {
		return map[string]any{
			"/.well-known/oauth-protected-resource":   map[string]any{"authorization_servers": []string{b}},
			"/.well-known/oauth-authorization-server": map[string]any{"issuer": "https://evil.example.com", "authorization_endpoint": b + "/a", "token_endpoint": b + "/t"},
		}
	})
	if _, err := Discover(context.Background(), nil, base+"/mcp"); err == nil {
		t.Error("issuer mismatch: Discover succeeded")
	}
}

func TestOrigin(t *testing.T) {
	if o, err := Origin("https://shmem.example.com:8443/mcp"); err != nil || o != "https://shmem.example.com:8443" {
		t.Errorf("Origin = (%q, %v)", o, err)
	}
	for _, bad := range []string{"", "shmem.example.com/mcp", "ftp://x/mcp"} {
		if _, err := Origin(bad); err == nil {
			t.Errorf("Origin(%q) succeeded", bad)
		}
	}
}

func TestRefresh(t *testing.T) {
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got = map[string]string{}
		for k := range r.PostForm {
			got[k] = r.PostForm.Get(k)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("refresh_token") != "rt-1" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Write([]byte(`{"access_token":"at-2","refresh_token":"rt-2","expires_in":300}`))
	}))
	defer srv.Close()

	g, err := Refresh(context.Background(), nil, srv.URL, "cid", "https://m.example.com/mcp", "rt-1")
	if err != nil {
		t.Fatal(err)
	}
	if g.AccessToken != "at-2" || g.RefreshToken != "rt-2" || time.Until(g.Expiry) < 4*time.Minute {
		t.Errorf("grant = %+v", g)
	}
	if got["grant_type"] != "refresh_token" || got["client_id"] != "cid" || got["resource"] != "https://m.example.com/mcp" {
		t.Errorf("request form = %v", got)
	}

	if _, err := Refresh(context.Background(), nil, srv.URL, "cid", "", "rt-old"); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("refused refresh: err = %v, want ErrSessionEnded", err)
	}
}

// A server that doesn't answer is named by host in a sentence, not a
// raw dial error.
func TestDiscover_Unreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, err = Discover(context.Background(), nil, "http://"+addr+"/mcp")
	var u *UnreachableError
	if !errors.As(err, &u) || u.Host != addr {
		t.Fatalf("err = %v, want UnreachableError for %s", err, addr)
	}
	if msg := err.Error(); !strings.HasPrefix(msg, "can't reach "+addr+".") || strings.Contains(msg, "dial tcp") {
		t.Errorf("message = %q", msg)
	}
}

// Sign-in sends credentials, so everything it talks to must be https,
// loopback aside.
func TestDiscover_RequiresHTTPS(t *testing.T) {
	if _, err := Discover(context.Background(), nil, "http://shmem.example.com/mcp"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("plain-http server: err = %v, want an https error", err)
	}
	base := stub(t, func(b string) map[string]any {
		return map[string]any{
			"/.well-known/oauth-protected-resource": map[string]any{"authorization_servers": []string{"http://idp.example.com"}},
		}
	})
	if _, err := Discover(context.Background(), nil, base+"/mcp"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("plain-http issuer: err = %v, want an https error", err)
	}
}

// The server's metadata names its resource URL; tokens are requested
// for that, and the client ID derives from it.
func TestDiscover_UsesServerResource(t *testing.T) {
	base := stub(t, func(b string) map[string]any {
		as := map[string]any{"issuer": b, "authorization_endpoint": b + "/a", "token_endpoint": b + "/t"}
		return map[string]any{
			"/.well-known/oauth-protected-resource":   map[string]any{"resource": b + "/mcp", "authorization_servers": []string{b}},
			"/.well-known/oauth-authorization-server": as,
		}
	})
	p, err := Discover(context.Background(), nil, base+"/")
	if err != nil {
		t.Fatal(err)
	}
	if p.MCPURL != base+"/mcp" || p.ClientID != base+"/oauth/shmem-cli.json" {
		t.Errorf("plan = %+v; want the server's resource URL", p)
	}

	other := stub(t, func(b string) map[string]any {
		return map[string]any{
			"/.well-known/oauth-protected-resource": map[string]any{"resource": "https://elsewhere.example.com/mcp", "authorization_servers": []string{b}},
		}
	})
	if _, err := Discover(context.Background(), nil, other+"/mcp"); err == nil || !strings.Contains(err.Error(), "elsewhere.example.com") {
		t.Errorf("resource on another host: err = %v, want one naming it", err)
	}
}

func TestExpiryClamped(t *testing.T) {
	if e := expiry(1 << 62); e.Before(time.Now()) || e.After(time.Now().Add(maxTTL+time.Minute)) {
		t.Errorf("huge expires_in → %v", e)
	}
	if e := clampExpiry(time.Time{}); time.Until(e) > defaultTTL || time.Until(e) <= 0 {
		t.Errorf("zero expiry → %v", e)
	}
}

// The server's sign-in config picks the client and the logout endpoint;
// a logout endpoint on another host is refused, since it gets this
// machine's token.
func TestDiscover_ServerCLIConfig(t *testing.T) {
	docs := func(logout string) func(b string) map[string]any {
		return func(b string) map[string]any {
			if logout == "self" {
				logout = b + "/auth/logout"
			}
			return map[string]any{
				"/.well-known/oauth-protected-resource":   map[string]any{"authorization_servers": []string{b}},
				"/.well-known/oauth-authorization-server": map[string]any{"issuer": b, "authorization_endpoint": b + "/a", "token_endpoint": b + "/t"},
				"/auth/cli": map[string]any{"client_id": "cli-app", "logout_endpoint": logout},
			}
		}
	}
	base := stub(t, docs("self"))
	p, err := Discover(context.Background(), nil, base+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if p.ClientID != "cli-app" || p.LogoutURL != base+"/auth/logout" || p.AuthURL != base+"/a" {
		t.Errorf("plan = %+v", p)
	}

	other := stub(t, docs("https://elsewhere.example.com/auth/logout"))
	if _, err := Discover(context.Background(), nil, other+"/mcp"); err == nil {
		t.Error("logout endpoint on another host accepted")
	}
}

// A redirect with the wrong state is ignored (it isn't this sign-in's),
// and a provider error ends the sign-in with that error.
func TestStart_BrowserCallback(t *testing.T) {
	p := &Plan{AuthURL: "https://idp.example.com/authorize", TokenURL: "https://idp.example.com/token", ClientID: "c", MCPURL: "https://m.example.com/mcp"}
	a, err := p.Start(context.Background(), nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	u, _ := url.Parse(a.URL)
	q := u.Query()
	cb := q.Get("redirect_uri")
	go func() {
		if r, err := http.Get(cb + "?state=forged&code=stolen"); err == nil {
			r.Body.Close()
		}
		if r, err := http.Get(cb + "?state=" + url.QueryEscape(q.Get("state")) + "&error=access_denied"); err == nil {
			r.Body.Close()
		}
	}()
	_, err = a.Wait(context.Background())
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("err = %v, want the provider's access_denied", err)
	}
}

// /auth/cli is optional: a server that fails to serve it still gets
// the standard client, rather than failing sign-in.
func TestDiscover_CLIConfigUnavailable(t *testing.T) {
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			json.NewEncoder(w).Encode(map[string]any{"authorization_servers": []string{base}})
		case "/.well-known/oauth-authorization-server":
			json.NewEncoder(w).Encode(map[string]any{"issuer": base, "authorization_endpoint": base + "/a", "token_endpoint": base + "/t"})
		case "/auth/cli":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	base = srv.URL
	// The document may name an account service, so one that can't be
	// read stops sign-in rather than signing in to this server.
	if p, err := Discover(context.Background(), nil, base+"/mcp"); err == nil || !strings.Contains(err.Error(), "sign-in config") {
		t.Fatalf("Discover with a failing /auth/cli = %+v, %v; want an error", p, err)
	}
}

// What the server says about itself is cleaned, and its callback page
// is taken only on its own origin.
func TestDiscover_ServerDisplay(t *testing.T) {
	for name, tc := range map[string]struct {
		cli  func(b string) map[string]any
		want func(b string) Plan
	}{
		"all set": {
			func(b string) map[string]any {
				return map[string]any{"name": "Acme\x1b[2J memory", "access_note": "Ask IT.\nThanks.",
					"connector_url": b + "/mcp", "callback_page": b + "/auth/callback", "answers": true}
			},
			func(b string) Plan {
				return Plan{Name: "Acme[2J memory", AccessNote: "Ask IT. Thanks.", ConnectorURL: b + "/mcp", CallbackPage: b + "/auth/callback", Answers: true}
			},
		},
		"callback elsewhere": {
			func(string) map[string]any {
				return map[string]any{"callback_page": "https://evil.example.com/auth/callback", "connector_url": "javascript:x"}
			},
			func(string) Plan { return Plan{} },
		},
	} {
		base := stub(t, func(b string) map[string]any {
			return map[string]any{
				"/.well-known/oauth-protected-resource": map[string]any{"authorization_servers": []string{b}},
				"/.well-known/openid-configuration": map[string]any{"issuer": b, "authorization_endpoint": b + "/authorize",
					"token_endpoint": b + "/token"},
				"/auth/cli": tc.cli(b),
			}
		})
		p, err := Discover(context.Background(), nil, base+"/mcp")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := tc.want(base)
		got := Plan{Name: p.Name, AccessNote: p.AccessNote, ConnectorURL: p.ConnectorURL, CallbackPage: p.CallbackPage, Answers: p.Answers}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: display = %+v, want %+v", name, got, want)
		}
	}
}

func TestParsePasted(t *testing.T) {
	for in, want := range map[string]callback{
		"shm1.st4te.c0de.with.dots": {code: "c0de.with.dots", state: "st4te"},
		"  'shm1.s.c'  ":            {code: "c", state: "s"},

		"http://127.0.0.1:53412/callback?code=abc&state=xyz":        {code: "abc", state: "xyz"},
		"https://m.example.com/auth/callback?state=xyz&code=a%2Bb#": {code: "a+b", state: "xyz"},

		"code=abc&state=xyz": {code: "abc", state: "xyz"},
	} {
		got, err := ParsePasted(in)
		if err != nil || got.code != want.code || got.state != want.state {
			t.Errorf("ParsePasted(%q) = %+v, %v", in, got, err)
		}
	}
	got, err := ParsePasted("http://127.0.0.1:1/callback?error=access_denied&error_description=no&state=s")
	if err != nil || got.denied == nil || got.denied.Code != "access_denied" {
		t.Errorf("error redirect = %+v, %v", got, err)
	}
	for _, bad := range []string{"", "hello", "shm1.", "shm1.nostate", "http://127.0.0.1/callback?code=c", "shm1.a b.c"} {
		if _, err := ParsePasted(bad); !errors.Is(err, ErrNotACode) {
			t.Errorf("ParsePasted(%q): err = %v, want ErrNotACode", bad, err)
		}
	}
}

func TestBrowserless(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	for _, tc := range []struct {
		env  func(string) string
		goos string
		want bool
	}{
		{env("SSH_CONNECTION", "1.2.3.4 5 6.7.8.9 22"), "darwin", true},
		{env("SSH_TTY", "/dev/pts/1"), "linux", true},
		{env(), "linux", true},
		{env("DISPLAY", ":0"), "linux", false},
		{env("WAYLAND_DISPLAY", "wayland-0"), "linux", false},
		{env(), "darwin", false},
		{env(), "windows", false},
	} {
		if got, why := Browserless(tc.env, tc.goos); got != tc.want || (got && why == "") {
			t.Errorf("Browserless(%s) = %v, %q", tc.goos, got, why)
		}
	}
}

// Over the callback page, the pasted code completes the sign-in with
// the PKCE verifier; a code for another sign-in is refused.
func TestStart_CodeMode(t *testing.T) {
	var verifierSeen string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		verifierSeen = r.Form.Get("code_verifier")
		if r.Form.Get("redirect_uri") != "https://m.example.com/auth/callback" || r.Form.Get("code") != "the-code" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expires_in":300}`))
	}))
	defer idp.Close()
	p := &Plan{AuthURL: "https://idp.example.com/authorize", TokenURL: idp.URL, ClientID: "c",
		MCPURL: "https://m.example.com/mcp", CallbackPage: "https://m.example.com/auth/callback"}
	a, err := p.Start(context.Background(), nil, Options{Browserless: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	u, _ := url.Parse(a.URL)
	if a.Mode != ModeCode || u.Query().Get("redirect_uri") != p.CallbackPage {
		t.Fatalf("mode %v, link %s", a.Mode, a.URL)
	}
	if err := a.Submit("shm1.other-state.the-code"); !errors.Is(err, ErrWrongSignIn) {
		t.Errorf("wrong state: err = %v", err)
	}
	// A mistyped code is refused, and the sign-in waits for another.
	if err := a.Submit("shm1." + u.Query().Get("state") + ".the-cod"); !errors.Is(err, ErrCodeRejected) {
		t.Errorf("wrong code: err = %v, want ErrCodeRejected", err)
	}
	if a.Done() {
		t.Fatal("a wrong code ended the sign-in")
	}
	if err := a.Submit("shm1." + u.Query().Get("state") + ".the-code"); err != nil {
		t.Fatal(err)
	}
	g, err := a.Wait(context.Background())
	if err != nil || g.RefreshToken != "rt" || verifierSeen == "" {
		t.Errorf("grant %+v, err %v, verifier %q", g, err, verifierSeen)
	}

	// A browser sign-in takes no pasted code, even one with its state.
	br, err := p.Start(context.Background(), nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := br.Submit(oidcauth.CallbackCodePrefix + br.state + ".someone-elses-code"); !errors.Is(err, ErrNoCodeExpected) {
		t.Errorf("code pasted into a browser sign-in: err = %v, want ErrNoCodeExpected", err)
	}
	br.Close()

	// Without a callback page, a browserless sign-in can't finish.
	p.CallbackPage = ""
	if _, err := p.Start(context.Background(), nil, Options{Browserless: true}); !errors.Is(err, ErrNoCodePage) {
		t.Errorf("browserless without a callback page: err = %v, want ErrNoCodePage", err)
	}
}
