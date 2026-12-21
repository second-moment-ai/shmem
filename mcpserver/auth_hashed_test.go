package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// A keys.json holding hashed keys authenticates over HTTP like a
// plaintext one; revoked keys and a file with a malformed digest are
// refused.
func TestHTTPAuth_HashedKeys(t *testing.T) {
	root := t.TempDir()
	SetServerRoot(root)
	userRegistry.Store(nil)
	t.Cleanup(func() { userRegistry.Store(nil) })
	t.Setenv("SHMEM_OAUTH_ISSUER", "")

	revoked := time.Now().Add(-time.Minute)
	keysPath := filepath.Join(root, "keys.json")
	if err := keysfile.Save(keysPath, &keysfile.File{
		HashedKeys: map[string]keysfile.HashedEntry{
			"k_live":    {SHA256: keysfile.HashToken("shmem_live"), User: "alice", Root: filepath.Join(root, "alice")},
			"k_revoked": {SHA256: keysfile.HashToken("shmem_revoked"), User: "bob", Revoked: &revoked},
		},
		Keys: map[string]keysfile.Entry{"sk-plain": {User: "carol", Root: filepath.Join(root, "carol")}},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := httptest.NewServer(NewHTTPHandler(ctx, NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test"))
	t.Cleanup(srv.Close)

	for token, want := range map[string]int{
		"shmem_live":                     http.StatusOK,
		"sk-plain":                       http.StatusOK,
		"shmem_revoked":                  http.StatusUnauthorized,
		keysfile.HashToken("shmem_live"): http.StatusUnauthorized, // the stored digest is not a token
		"":                               http.StatusUnauthorized,
	} {
		if resp := initialize(t, srv, token); resp.StatusCode != want {
			t.Errorf("token %q: status %d, want %d", token, resp.StatusCode, want)
		}
	}
}

func TestHTTPAuth_MalformedDigestFailsClosed(t *testing.T) {
	root := t.TempDir()
	SetServerRoot(root)
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	keysPath := filepath.Join(root, "keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"hashed_keys":{"k_1":{"sha256":"not-hex","user":"a"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(NewHTTPHandler(ctx, NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test"))
	defer srv.Close()
	for _, token := range []string{"", "not-hex", "anything"} {
		if resp := initialize(t, srv, token); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("malformed keys file, token %q: status %d, want 401", token, resp.StatusCode)
		}
	}
}
