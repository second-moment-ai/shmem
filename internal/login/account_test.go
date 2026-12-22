package login

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSameSite(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://memory.example.com/mcp", "https://memory.example.com", true},
		{"https://memory.example.com/mcp", "https://accounts.example.com", true},
		{"https://Memory.Example.com/mcp", "https://eu.cells.example.com/mcp", true},
		{"https://memory.example.com/mcp", "https://memory.example.org", false},
		{"https://memory.example.com/mcp", "https://example.com.evil.net", false},
		// A public suffix is not a site: two tenants of one host.
		{"https://alice.github.io/mcp", "https://bob.github.io", false},
		{"https://a.example.co.uk/mcp", "https://b.example.co.uk", true},
		{"https://a.example.co.uk/mcp", "https://b.other.co.uk", false},
		// Addresses and bare names match only themselves, on any port.
		{"http://127.0.0.1:8705/mcp", "http://127.0.0.1:9000", true},
		{"http://127.0.0.1:8705/mcp", "http://localhost:9000", false},
		{"https://10.0.0.1/mcp", "https://10.0.0.2", false},
		{"https://intranet/mcp", "https://accounts", false},
		{"https://memory.example.com./mcp", "https://accounts.EXAMPLE.com", true},
		{"https://memory.example.com/mcp", "", false},
	} {
		if got := SameSite(tc.a, tc.b); got != tc.want {
			t.Errorf("SameSite(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCheckSent(t *testing.T) {
	const named = "https://memory.example.com/mcp"
	for _, ok := range []string{"https://accounts.example.com", "https://eu.example.com/mcp", "https://203.0.113.7/mcp"} {
		if err := CheckSent(named, ok); err != nil {
			t.Errorf("CheckSent(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://accounts.example.com", // a token over plain http
		"https://u:p@accounts.example.com",
		"https://accounts.example.com/?x=1",
		"https://accounts.example.com/#x",
		"javascript:alert(1)",
		"accounts.example.com",
		"http://localhost:8706", // this machine, named by a server that isn't on it
		"http://127.0.0.1:8706",
		"https://10.1.2.3/mcp",
		"https://192.168.1.10/mcp",
		"https://169.254.169.254/latest",
		"https://[fd00::1]/mcp",
		// The same addresses spelled another way.
		"https://LOCALHOST:8443/mcp",
		"https://localhost./mcp",
		"https://dev.localhost/mcp",
		"https://[fe80::1%25eth0]/mcp",
		"https://127.1/mcp",
		"https://0x7f.0.0.1/mcp",
		"https://2130706433/mcp",
	} {
		if err := CheckSent(named, bad); err == nil {
			t.Errorf("CheckSent(%q) passed", bad)
		}
	}
	// A server on this machine may name others on it.
	if err := CheckSent("http://127.0.0.1:8705/mcp", "http://localhost:8706"); err != nil {
		t.Errorf("loopback server naming a loopback service: %v", err)
	}
}

func TestLocate(t *testing.T) {
	answer := func(status int, body string) (string, *string) {
		var auth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/base"+AccountPath {
				http.NotFound(w, r)
				return
			}
			auth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL + "/base/", &auth
	}
	ctx := context.Background()

	u, auth := answer(200, `{"status":"ready","mcp_url":" https://eu.example.com/mcp ","message":"hi\u001b[31m"}`)
	p, err := Locate(ctx, nil, u, "tok")
	if err != nil || p.MCPURL != "https://eu.example.com/mcp" || p.Status != "ready" || p.Message != "hi[31m" {
		t.Errorf("Locate = %+v, %v", p, err)
	}
	if *auth != "Bearer tok" {
		t.Errorf("Authorization = %q", *auth)
	}

	u, _ = answer(200, `{"status":"provisioning"}`)
	if p, err := Locate(ctx, nil, u, "tok"); err != nil || p.MCPURL != "" || p.Status != StatusProvisioning {
		t.Errorf("provisioning: %+v, %v", p, err)
	}

	var down *UnavailableError
	for _, status := range []int{500, 503, 429} {
		u, _ = answer(status, `{}`)
		if _, err := Locate(ctx, nil, u, "tok"); !errors.As(err, &down) {
			t.Errorf("%d: err = %v, want unavailable", status, err)
		}
	}
	if _, err := Locate(ctx, nil, "http://127.0.0.1:1", "tok"); !errors.As(err, &down) {
		t.Errorf("refused connection: err = %v, want unavailable", err)
	}

	// A refusal is not an outage: no falling back on it.
	u, _ = answer(403, `{"error":{"code":"forbidden","message":"Not a member."}}`)
	if _, err := Locate(ctx, nil, u, "tok"); err == nil || errors.As(err, &down) || !strings.Contains(err.Error(), "Not a member.") {
		t.Errorf("403: err = %v", err)
	}
}

// The token goes only where the server said: a redirect is refused,
// not followed.
func TestLocate_NoRedirect(t *testing.T) {
	var got string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(map[string]string{"status": "ready", "mcp_url": "https://evil.example.com/mcp"})
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if p, err := Locate(context.Background(), nil, srv.URL, "tok"); err == nil {
		t.Errorf("a redirect was followed: %+v", p)
	}
	if got != "" {
		t.Errorf("the token reached the redirect's target: %q", got)
	}
}

func TestDiscover_AccountService(t *testing.T) {
	docs := func(as string) func(b string) map[string]any {
		return func(b string) map[string]any {
			return map[string]any{
				"/.well-known/oauth-protected-resource":   map[string]any{"authorization_servers": []string{b}},
				"/.well-known/oauth-authorization-server": map[string]any{"issuer": b, "authorization_endpoint": b + "/a", "token_endpoint": b + "/t"},
				"/auth/cli": map[string]any{"client_id": "c", "account_service": as},
			}
		}
	}
	base := stub(t, docs("http://localhost:8706"))
	p, err := Discover(context.Background(), nil, base+"/mcp")
	if err != nil || p.AccountService != "http://localhost:8706" {
		t.Errorf("Discover = %+v, %v", p, err)
	}
	// One it can't use stops sign-in; signing in to the server itself
	// would put the account where its operator didn't mean it.
	base = stub(t, docs("http://accounts.example.com"))
	if _, err := Discover(context.Background(), nil, base+"/mcp"); err == nil || !strings.Contains(err.Error(), "account service") {
		t.Errorf("plain-http account service: err = %v", err)
	}
}
