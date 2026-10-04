package keysfile

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth"
)

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")

	kf := File{
		Keys: map[string]Entry{
			"sk-alice-123": {User: "alice@macbook", Agent: "claude-code"},
			"sk-bob-456":   {User: "bob@workstation", Agent: "cursor"},
		},
	}
	data, _ := json.Marshal(kf)
	os.WriteFile(path, data, 0600)

	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(loaded.Keys))
	}
	if loaded.Keys["sk-alice-123"].User != "alice@macbook" {
		t.Error("alice key not loaded correctly")
	}
}

func TestLoadMissing(t *testing.T) {
	kf, err := Load("/nonexistent/keys.json")
	if err != nil {
		t.Fatalf("expected nil error for missing file, got: %v", err)
	}
	if kf != nil {
		t.Error("expected nil for missing file")
	}
}

func TestLoadEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	os.WriteFile(path, []byte(`{"keys":{}}`), 0600)

	_, err := Load(path)
	if err == nil {
		t.Error("expected error for empty keys")
	}
}

func TestRegistryVerify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeysFile(t, path, File{Keys: map[string]Entry{
		"sk-alice-123": {User: "alice@macbook", Agent: "claude-code", Root: "/data/alice"},
		"sk-bob-456":   {User: "bob@workstation", Agent: "cursor"},
	}})
	r, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id, err := r.Verify(ctx, "sk-alice-123")
	if err != nil {
		t.Fatalf("alice key should be valid: %v", err)
	}
	want := serverauth.Identity{User: "alice@macbook", Agent: "claude-code", Root: "/data/alice"}
	if id != want {
		t.Errorf("Verify(alice) = %+v, want %+v", id, want)
	}

	id, err = r.Verify(ctx, "sk-bob-456")
	if err != nil {
		t.Fatalf("bob key should be valid: %v", err)
	}
	if id.User != "bob@workstation" {
		t.Errorf("User = %q, want %q", id.User, "bob@workstation")
	}

	if _, err := r.Verify(ctx, "sk-invalid"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("invalid key: err = %v, want ErrInvalidToken", err)
	}
}
