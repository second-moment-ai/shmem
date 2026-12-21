package keysfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRevokeUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeysFile(t, path, File{
		HashedKeys: map[string]HashedEntry{
			"k_a1": {SHA256: HashToken("h-alice"), User: "alice"},
			"k_b1": {SHA256: HashToken("h-bob"), User: "bob"},
		},
		Keys: map[string]Entry{"p-alice": {User: "alice"}, "p-bob": {User: "bob"}},
	})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	n, err := RevokeUser(path, "alice", time.Now())
	if err != nil || n != 2 {
		t.Fatalf("RevokeUser = (%d, %v), want (2, nil)", n, err)
	}
	if err := r.Reload(); err != nil {
		t.Fatal(err)
	}
	for tok, want := range map[string]bool{"h-alice": false, "p-alice": false, "h-bob": true, "p-bob": true} {
		if _, ok := r.Lookup(tok); ok != want {
			t.Errorf("Lookup(%s) = %v, want %v", tok, ok, want)
		}
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), "p-alice") {
		t.Error("revoked plaintext token still in the file")
	}
	if n, err := RevokeUser(path, "alice", time.Now()); err != nil || n != 0 {
		t.Errorf("second RevokeUser = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := RevokeUser(filepath.Join(t.TempDir(), "keys.json"), "alice", time.Now()); err != nil || n != 0 {
		t.Errorf("missing file = (%d, %v), want (0, nil)", n, err)
	}
}

// Revoking the only user's keys leaves entries behind, so the reload
// applies instead of being skipped as an empty file.
func TestRevokeUserLastKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeysFile(t, path, File{Keys: map[string]Entry{"p-only": {User: "solo"}}})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RevokeUser(path, "solo", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.Reload(); err != nil {
		t.Fatalf("reload after revoking every key: %v", err)
	}
	if _, ok := r.Lookup("p-only"); ok {
		t.Error("revoked key still works")
	}
}
