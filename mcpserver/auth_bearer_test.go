package mcpserver

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/bearerauth"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// apiKeys is a bearerauth.Provider over a fixed key → email map.
type apiKeys map[string]string

func (k apiKeys) Recognizes(token string) bool { return strings.HasPrefix(token, "sk_") }

func (k apiKeys) Lookup(_ context.Context, token string) (bearerauth.Subject, error) {
	email, ok := k[token]
	if !ok {
		return bearerauth.Subject{}, serverauth.ErrInvalidToken
	}
	return bearerauth.Subject{ID: token, Email: email}, nil
}

func withBearer(t *testing.T, p bearerauth.Provider, routes func(*accountdb.DB) map[string]http.Handler) {
	t.Helper()
	SetBearerProvider(p)
	SetExtraRoutes(routes)
	t.Cleanup(func() {
		SetBearerProvider(nil)
		SetExtraRoutes(nil)
	})
}

// API keys work alone (no OIDC), provision accounts in auth.db, and
// appear in cross-user resolution; the build's extra routes are
// mounted and handed the account database.
func TestHTTPAuth_BearerProvider(t *testing.T) {
	var gotDB *accountdb.DB
	withBearer(t, apiKeys{"sk_alice": "alice@app.example.com"}, func(db *accountdb.DB) map[string]http.Handler {
		gotDB = db
		return map[string]http.Handler{
			"GET /v1/extra": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		}
	})
	srv, root := authHTTPServer(t, nil, nil)

	if gotDB == nil {
		t.Fatal("extra routes were not handed the account database")
	}
	if resp := initialize(t, srv, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", resp.StatusCode)
	}
	if resp := initialize(t, srv, "sk_mallory"); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unknown key: status %d, want 401", resp.StatusCode)
	}
	if resp := initialize(t, srv, "sk_alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("API key: status %d, want 200", resp.StatusCode)
	}
	want := filepath.Join(root, "users", "alice-app-example-com")
	if got := userRegistry.Load().LookupRoot("alice@app.example.com"); got != want {
		t.Errorf("provisioned root = %q, want %q", got, want)
	}
	if a, ok, err := gotDB.Get("alice@app.example.com"); err != nil || !ok || a.Root != want {
		t.Errorf("auth.db account: %+v %v %v", a, ok, err)
	}

	r, err := http.Get(srv.URL + "/v1/extra")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusTeapot {
		t.Errorf("extra route: status %d, want 418", r.StatusCode)
	}
}

// Beside keys.json and OIDC, each provider still accepts its own
// tokens, and an OIDC sign-in and an API key for one email share an
// account.
func TestHTTPAuth_BearerBesideKeysAndOIDC(t *testing.T) {
	withBearer(t, apiKeys{"sk_dana": "dana@example.com"}, nil)
	iss := oidctest.New(t)
	srv, _ := authHTTPServer(t, iss, map[string]keysfile.Entry{
		"sk-carol": {User: "carol", Root: "/data/carol"},
	})
	if resp := initialize(t, srv, "sk-carol"); resp.StatusCode != http.StatusOK {
		t.Errorf("keys.json token: status %d", resp.StatusCode)
	}
	tok := iss.Token(t, map[string]any{"sub": "u1", "aud": testResource, "email": "dana@example.com"})
	if resp := initialize(t, srv, tok); resp.StatusCode != http.StatusOK {
		t.Fatalf("OIDC token: status %d", resp.StatusCode)
	}
	root := userRegistry.Load().LookupRoot("dana@example.com")
	if resp := initialize(t, srv, "sk_dana"); resp.StatusCode != http.StatusOK {
		t.Fatalf("API key: status %d", resp.StatusCode)
	}
	if got := userRegistry.Load().LookupRoot("dana@example.com"); got != root {
		t.Errorf("API key resolved to %q, sign-in to %q", got, root)
	}
}
