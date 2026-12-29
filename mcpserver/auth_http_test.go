package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

const (
	testDomain   = "memory.example.com"
	testResource = "https://memory.example.com/mcp"
)

// authHTTPServer starts NewHTTPHandler over a fresh server root. With
// iss non-nil, OIDC is enabled against it.
func authHTTPServer(t *testing.T, iss *oidctest.Issuer, keys map[string]keysfile.Entry) (*httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	SetServerRoot(root)
	userRegistry.Store(nil)
	t.Cleanup(func() { userRegistry.Store(nil) })

	keysPath := ""
	if keys != nil {
		keysPath = filepath.Join(root, "keys.json")
		data, _ := json.Marshal(keysfile.File{Keys: keys})
		if err := os.WriteFile(keysPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	if iss != nil {
		t.Setenv("SHMEM_OAUTH_ISSUER", iss.URL)
		t.Setenv("SHMEM_SERVER_DOMAIN", testDomain)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := NewHTTPHandler(ctx, NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test")
	srv := httptest.NewServer(h)
	// Runs after the server has closed, when no request can start another
	// scan, and before the roots above are removed: cleanups run
	// last-registered first.
	t.Cleanup(waitScanJobs)
	t.Cleanup(srv.Close)
	return srv, root
}

// waitScanJobs waits for the scans still running to finish. A scan
// (scans.create) runs on after its request is answered, and opens the
// account's store as it goes, which creates the store's directory. Left
// running past the test, it does that while t.TempDir's cleanup removes
// the directory, which then fails with "directory not empty", or
// afterwards, which leaves the directory behind.
func waitScanJobs() {
	scanJobs.Lock()
	var running []*scanJob
	for _, j := range scanJobs.m {
		if j.job.Finished.IsZero() {
			running = append(running, j)
		}
	}
	scanJobs.Unlock()
	for _, j := range running {
		<-j.done
	}
}

// initialize sends an MCP initialize request with token and returns the
// HTTP response.
func initialize(t *testing.T, srv *httptest.Server, token string) *http.Response {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestHTTPAuth_KeysAndOIDCTogether(t *testing.T) {
	iss := oidctest.New(t)
	srv, root := authHTTPServer(t, iss, map[string]keysfile.Entry{
		"sk-carol": {User: "carol", Root: "/data/carol"},
	})

	// No token: 401, pointing the client at the resource metadata.
	resp := initialize(t, srv, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: status %d, want 401", resp.StatusCode)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.Contains(got,
		`resource_metadata="https://memory.example.com/.well-known/oauth-protected-resource/mcp"`) {
		t.Errorf("WWW-Authenticate = %q, want a resource_metadata pointer", got)
	}

	// The metadata itself is public.
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		r, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			AuthorizationServers []string `json:"authorization_servers"`
		}
		json.NewDecoder(r.Body).Decode(&doc)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != iss.URL {
			t.Errorf("GET %s: status %d, doc %+v", path, r.StatusCode, doc)
		}
	}

	// A keys.json token still works beside OIDC.
	if resp := initialize(t, srv, "sk-carol"); resp.StatusCode != http.StatusOK {
		t.Errorf("keys.json token: status %d, want 200", resp.StatusCode)
	}

	// An OIDC token is accepted, and its first use provisions an
	// account that cross-user resolution can see at once.
	tok := iss.Token(t, map[string]any{"sub": "u1", "aud": testResource, "email": "dana@example.com"})
	if resp := initialize(t, srv, tok); resp.StatusCode != http.StatusOK {
		t.Fatalf("OIDC token: status %d, want 200", resp.StatusCode)
	}
	ur := userRegistry.Load()
	if got, want := ur.LookupRoot("dana@example.com"), filepath.Join(root, "users", "dana-example-com"); got != want {
		t.Errorf("provisioned root = %q, want %q", got, want)
	}
	if got := ur.LookupRoot("carol"); got != "/data/carol" {
		t.Errorf("keys.json user dropped from registry after provisioning: carol → %q", got)
	}

	// A token for some other client is refused.
	wrong := iss.Token(t, map[string]any{"sub": "u2", "aud": "https://other-app.example.com/mcp", "email": "eve@example.com"})
	if resp := initialize(t, srv, wrong); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong-audience token: status %d, want 401", resp.StatusCode)
	}
}

// Configured auth that fails to come up must refuse requests, never
// fall through to running without auth.
func TestHTTPAuth_FailsClosed(t *testing.T) {
	root := t.TempDir()
	SetServerRoot(root)
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := NewHTTPHandler(ctx, NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "",
		filepath.Join(root, "missing-keys.json"), "test")
	srv := httptest.NewServer(h)
	defer srv.Close()

	if resp := initialize(t, srv, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unloadable keys file: status %d, want 401", resp.StatusCode)
	}
	if resp := initialize(t, srv, "anything"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unloadable keys file, some token: status %d, want 401", resp.StatusCode)
	}
}

// The CLI's OAuth client is the metadata document the server publishes:
// public, and naming itself as its client ID.
func TestHTTPAuth_ClientMetadata(t *testing.T) {
	iss := oidctest.New(t)
	srv, _ := authHTTPServer(t, iss, nil)
	resp, err := http.Get(srv.URL + "/oauth/shmem-cli.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		ClientID   string   `json:"client_id"`
		GrantTypes []string `json:"grant_types"`
		AuthMethod string   `json:"token_endpoint_auth_method"`
	}
	json.NewDecoder(resp.Body).Decode(&doc)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || doc.ClientID != "https://memory.example.com/oauth/shmem-cli.json" ||
		strings.Join(doc.GrantTypes, " ") != "authorization_code refresh_token" ||
		doc.AuthMethod != "none" {
		t.Errorf("client metadata: status %d, %+v", resp.StatusCode, doc)
	}

	// Without OIDC there is no client to describe.
	plain, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: "/data/carol"}})
	resp, err = http.Get(plain.URL + "/oauth/shmem-cli.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Error("client metadata served without OIDC")
	}
}

// A keys.json user who starts signing in with the same email keeps
// their data root: no second, empty account appears beside the first.
func TestHTTPAuth_SignInAdoptsKeysJSONAccount(t *testing.T) {
	iss := oidctest.New(t)
	srv, root := authHTTPServer(t, iss, map[string]keysfile.Entry{
		"sk-dana": {User: "dana@example.com", Root: "/data/dana"},
	})
	tok := iss.Token(t, map[string]any{"sub": "u1", "aud": testResource, "email": "dana@example.com"})
	if resp := initialize(t, srv, tok); resp.StatusCode != http.StatusOK {
		t.Fatalf("OIDC token: status %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "users", "dana-example-com")); !os.IsNotExist(err) {
		t.Errorf("a fresh root was created for an existing account (stat err %v)", err)
	}
	if got := userRegistry.Load().LookupRoot("dana@example.com"); got != "/data/dana" {
		t.Errorf("dana's root = %q, want /data/dana", got)
	}
}

// The CLI's sign-in config is public; logout needs a token, and the
// standard provider can't end sessions on request.
func TestHTTPAuth_CLIConfigAndLogout(t *testing.T) {
	iss := oidctest.New(t)
	srv, _ := authHTTPServer(t, iss, nil)

	resp, err := http.Get(srv.URL + "/auth/cli")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		ClientID string `json:"client_id"`
		Logout   string `json:"logout_endpoint"`
	}
	json.NewDecoder(resp.Body).Decode(&cfg)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || cfg.ClientID != "https://memory.example.com/oauth/shmem-cli.json" || cfg.Logout != "https://memory.example.com/auth/logout" {
		t.Errorf("CLI config: status %d, %+v", resp.StatusCode, cfg)
	}

	logout := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/auth/logout", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r.StatusCode
	}
	if got := logout(""); got != http.StatusUnauthorized {
		t.Errorf("logout without a token: %d, want 401", got)
	}
	tok := iss.Token(t, map[string]any{"sub": "u1", "aud": testResource, "sid": "s1", "email": "dana@example.com"})
	if got := logout(tok); got != http.StatusNotImplemented {
		t.Errorf("logout with the standard provider: %d, want 501", got)
	}
}

// Behind a reverse proxy on the same host, requests arrive on loopback
// with the public Host header. A server that requires a token accepts
// them; an open server keeps refusing them (DNS-rebinding protection).
func TestHTTPAuth_ProxiedHost(t *testing.T) {
	send := func(srv *httptest.Server, token string) int {
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
		req.Host = "shmem.example.com"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	authed, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	if got := send(authed, "sk-carol"); got != http.StatusOK {
		t.Errorf("authenticated server, proxied Host: %d, want 200", got)
	}
	if got := send(authed, ""); got != http.StatusUnauthorized {
		t.Errorf("authenticated server, proxied Host, no token: %d, want 401", got)
	}

	open, _ := authHTTPServer(t, nil, nil)
	if got := send(open, ""); got != http.StatusForbidden {
		t.Errorf("open server, proxied Host: %d, want 403 (rebinding protection kept)", got)
	}
}

// /health names a non-standard build when one is set, and omits the
// field for the standard build.
func TestHealthBuild(t *testing.T) {
	get := func() map[string]string {
		srv, _ := authHTTPServer(t, nil, nil)
		resp, err := http.Get(srv.URL + "/health")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var h map[string]string
		json.NewDecoder(resp.Body).Decode(&h)
		return h
	}
	if h := get(); h["status"] != "ok" || h["version"] != "test" || h["build"] != "" {
		t.Errorf("standard build: %v", h)
	}
	SetBuild("hosted-abc1234")
	t.Cleanup(func() { build.Store(nil) })
	if h := get(); h["build"] != "hosted-abc1234" || h["version"] != "test" {
		t.Errorf("named build: %v", h)
	}
}
