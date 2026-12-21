package keysfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/serverauth"
)

func TestNewTokenAndHash(t *testing.T) {
	a, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewToken()
	if a == b {
		t.Fatal("two tokens are equal")
	}
	if !strings.HasPrefix(a, "shmem_") || len(a) != len("shmem_")+43 {
		t.Errorf("token %q: want shmem_ and 43 base64url characters (256 bits)", a)
	}
	// Known SHA-256 vector, so the stored form is a plain, documented hash.
	if got, want := HashToken("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Errorf("HashToken(abc) = %s, want %s", got, want)
	}
}

func TestHashedKeysVerify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	writeKeysFile(t, path, File{
		HashedKeys: map[string]HashedEntry{
			"k_live":    {SHA256: HashToken("tok-live"), User: "alice", Agent: "cc", Root: "/data/alice"},
			"k_future":  {SHA256: HashToken("tok-future"), User: "bob", Expires: &future},
			"k_expired": {SHA256: HashToken("tok-expired"), User: "carol", Root: "/data/carol", Expires: &past},
			"k_revoked": {SHA256: HashToken("tok-revoked"), User: "dave", Root: "/data/dave", Revoked: &past},
		},
		Keys: map[string]Entry{"tok-plain": {User: "erin"}},
	})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for tok, user := range map[string]string{"tok-live": "alice", "tok-future": "bob", "tok-plain": "erin"} {
		id, err := r.Verify(ctx, tok)
		if err != nil || id.User != user {
			t.Errorf("Verify(%s) = (%+v, %v), want user %s", tok, id, err, user)
		}
	}
	if id, _ := r.Verify(ctx, "tok-live"); id != (serverauth.Identity{User: "alice", Agent: "cc", Root: "/data/alice"}) {
		t.Errorf("identity = %+v", id)
	}
	for _, tok := range []string{"tok-expired", "tok-revoked", "nope", "", HashToken("tok-live")} {
		if _, err := r.Verify(ctx, tok); !errors.Is(err, serverauth.ErrInvalidToken) {
			t.Errorf("Verify(%q): err = %v, want ErrInvalidToken", tok, err)
		}
	}

	// Expiry is checked at verification, not only at load.
	nowFunc = func() time.Time { return future.Add(time.Second) }
	t.Cleanup(func() { nowFunc = time.Now })
	if _, err := r.Verify(ctx, "tok-future"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("key past its expiry still verifies: %v", err)
	}

	// Revoked keys leave the directory; expired ones stay (the account
	// exists, the key just can't authenticate).
	users := r.Users()
	if _, ok := users["dave"]; ok {
		t.Error("revoked key's user is in Users")
	}
	if users["alice"] != "/data/alice" || users["carol"] != "/data/carol" {
		t.Errorf("Users = %v", users)
	}
}

// If a hand edit leaves the same digest in two entries, the usable one
// decides, whatever order the map yields them in.
func TestHashedLookupDuplicateDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	past := time.Now().Add(-time.Hour)
	writeKeysFile(t, path, File{HashedKeys: map[string]HashedEntry{
		"k_a": {SHA256: HashToken("same"), User: "old", Revoked: &past},
		"k_b": {SHA256: HashToken("same"), User: "new"},
	}})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if e, ok := r.Lookup("same"); !ok || e.User != "new" {
			t.Fatalf("Lookup = (%+v, %v), want the live entry", e, ok)
		}
	}
}

func TestLoadRejectsBadDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	for _, bad := range []string{"", "xyz", strings.Repeat("a", 63), strings.Repeat("g", 64)} {
		writeKeysFile(t, path, File{HashedKeys: map[string]HashedEntry{"k_x": {SHA256: bad, User: "u"}}})
		if _, err := Load(path); err == nil {
			t.Errorf("sha256 %q: Load succeeded, want error", bad)
		}
	}
}

// Revoking a server's only key must take effect on a running server:
// the revoked entry stays in the file, so the reload isn't mistaken for
// a truncated edit and skipped.
func TestReloadAppliesRevocationOfLastKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeysFile(t, path, File{HashedKeys: map[string]HashedEntry{"k_1": {SHA256: HashToken("t1"), User: "u"}}})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Lookup("t1"); !ok {
		t.Fatal("key should work before revocation")
	}
	now := time.Now()
	writeKeysFile(t, path, File{HashedKeys: map[string]HashedEntry{"k_1": {SHA256: HashToken("t1"), User: "u", Revoked: &now}}})
	if err := r.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Lookup("t1"); ok {
		t.Error("revoked key still works after reload")
	}
}

// A file that fails to parse at startup is an error (the server then
// refuses requests), and on reload keeps the last good set.
func TestMalformedFileFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(path, []byte(`{"hashed_keys": {`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(path); err == nil {
		t.Fatal("New on a malformed file succeeded")
	}
	writeKeysFile(t, path, File{HashedKeys: map[string]HashedEntry{"k_1": {SHA256: HashToken("t1"), User: "u"}}})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Reload(); err == nil {
		t.Error("Reload of malformed file succeeded")
	}
	if _, ok := r.Lookup("t1"); !ok {
		t.Error("last good key set was dropped")
	}
}

func TestSaveRoundTripAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	created := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	in := &File{HashedKeys: map[string]HashedEntry{"k_1": {SHA256: HashToken("t1"), User: "u", Label: "ci", Created: &created}}}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 && os.PathSeparator == '/' {
		t.Errorf("mode = %o, want 600", mode)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), `"keys"`) {
		t.Errorf("hashed-only file has a \"keys\" field (an older server would read it as plaintext tokens):\n%s", data)
	}
	out, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.HashedKeys["k_1"]; got.Label != "ci" || !got.Created.Equal(created) {
		t.Errorf("round trip = %+v", got)
	}
	entries, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".keys-*"))
	if len(entries) != 0 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestGenerated(t *testing.T) {
	tok, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if !Generated(tok) {
		t.Errorf("Generated(%q) = false for a NewToken token", tok)
	}
	for _, s := range []string{
		"sk-alice-abc123",
		"shmem_",
		"shmem_short",
		strings.TrimPrefix(tok, "shmem_"), // right length, no prefix
		tok[:len(tok)-1],                  // one character short
		tok + "A",                         // one character long
	} {
		if Generated(s) {
			t.Errorf("Generated(%q) = true", s)
		}
	}
}
