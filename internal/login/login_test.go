package login

import (
	"context"
	"encoding/json"
	"errors"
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
				"issuer":                        b + "/idp",
				"device_authorization_endpoint": b + "/idp/device",
				"token_endpoint":                b + "/idp/token",
				"revocation_endpoint":           b + "/idp/revoke",
				"scopes_supported":              []string{"openid", "email", "offline_access"},
			},
		}
	})
	p, err := Discover(context.Background(), nil, base+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	want := Plan{MCPURL: base + "/mcp", Origin: base, Issuer: base + "/idp",
		DeviceAuthURL: base + "/idp/device", TokenURL: base + "/idp/token", RevokeURL: base + "/idp/revoke",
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
			"/.well-known/oauth-authorization-server": map[string]any{"issuer": "https://evil.example.com", "device_authorization_endpoint": b + "/d", "token_endpoint": b + "/t"},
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
		as := map[string]any{"issuer": b, "device_authorization_endpoint": b + "/d", "token_endpoint": b + "/t"}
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
	if p.ClientID != "cli-app" || p.LogoutURL != base+"/auth/logout" || p.AuthURL != base+"/a" || p.DeviceAuthURL != "" {
		t.Errorf("plan = %+v", p)
	}
	if _, err := p.SignInDevice(context.Background(), nil, func(Prompt) {}); !errors.Is(err, ErrNoDeviceGrant) {
		t.Errorf("device sign-in without a device endpoint: %v", err)
	}

	other := stub(t, docs("https://elsewhere.example.com/auth/logout"))
	if _, err := Discover(context.Background(), nil, other+"/mcp"); err == nil {
		t.Error("logout endpoint on another host accepted")
	}
}

// A redirect with the wrong state is ignored (it isn't this sign-in's),
// and a provider error ends the sign-in with that error.
func TestSignInBrowser_Callback(t *testing.T) {
	p := &Plan{AuthURL: "https://idp.example.com/authorize", TokenURL: "https://idp.example.com/token", ClientID: "c", MCPURL: "https://m.example.com/mcp"}
	open := func(raw string) error {
		u, _ := url.Parse(raw)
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
		return nil
	}
	_, err := p.SignInBrowser(context.Background(), nil, open, func(string) {})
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
	p, err := Discover(context.Background(), nil, base+"/mcp")
	if err != nil {
		t.Fatalf("Discover with a failing /auth/cli: %v", err)
	}
	if p.ClientID != base+"/oauth/shmem-cli.json" || p.LogoutURL != "" {
		t.Errorf("plan = %+v; want the standard client", p)
	}
}
