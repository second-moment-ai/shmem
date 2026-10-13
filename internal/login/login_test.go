package login

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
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
		"no device endpoint": {func(b string) map[string]any {
			return map[string]any{
				"/.well-known/oauth-protected-resource": map[string]any{"authorization_servers": []string{b}},
				"/.well-known/openid-configuration":     map[string]any{"issuer": b, "token_endpoint": b + "/token"},
			}
		}, ErrNoDeviceGrant},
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
