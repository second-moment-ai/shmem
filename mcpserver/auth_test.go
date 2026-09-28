package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

func TestLoadAPIKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")

	kf := KeysFile{
		Keys: map[string]KeyEntry{
			"sk-alice-123": {User: "alice@macbook", Agent: "claude-code"},
			"sk-bob-456":   {User: "bob@workstation", Agent: "cursor"},
		},
	}
	data, _ := json.Marshal(kf)
	os.WriteFile(path, data, 0600)

	loaded, err := LoadAPIKeys(path)
	if err != nil {
		t.Fatalf("LoadAPIKeys: %v", err)
	}
	if len(loaded.Keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(loaded.Keys))
	}
	if loaded.Keys["sk-alice-123"].User != "alice@macbook" {
		t.Error("alice key not loaded correctly")
	}
}

func TestLoadAPIKeysMissing(t *testing.T) {
	kf, err := LoadAPIKeys("/nonexistent/keys.json")
	if err != nil {
		t.Fatalf("expected nil error for missing file, got: %v", err)
	}
	if kf != nil {
		t.Error("expected nil for missing file")
	}
}

func TestLoadAPIKeysEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.json")
	os.WriteFile(path, []byte(`{"keys":{}}`), 0600)

	_, err := LoadAPIKeys(path)
	if err == nil {
		t.Error("expected error for empty keys")
	}
}

func TestMultiKeyVerifier(t *testing.T) {
	keys := map[string]KeyEntry{
		"sk-alice-123": {User: "alice@macbook", Agent: "claude-code"},
		"sk-bob-456":   {User: "bob@workstation", Agent: "cursor"},
	}
	verifier := NewMultiKeyVerifier(keys)
	ctx := context.Background()
	req, _ := http.NewRequest("GET", "/", nil)

	// Valid key returns correct identity
	info, err := verifier(ctx, "sk-alice-123", req)
	if err != nil {
		t.Fatalf("alice key should be valid: %v", err)
	}
	if info.UserID != "alice@macbook" {
		t.Errorf("UserID = %q, want %q", info.UserID, "alice@macbook")
	}
	if agent, _ := info.Extra["caller_agent"].(string); agent != "claude-code" {
		t.Errorf("caller_agent = %q, want %q", agent, "claude-code")
	}

	// Second key works too
	info, err = verifier(ctx, "sk-bob-456", req)
	if err != nil {
		t.Fatalf("bob key should be valid: %v", err)
	}
	if info.UserID != "bob@workstation" {
		t.Errorf("UserID = %q, want %q", info.UserID, "bob@workstation")
	}

	// Invalid key
	_, err = verifier(ctx, "sk-invalid", req)
	if err != auth.ErrInvalidToken {
		t.Errorf("invalid key: err = %v, want ErrInvalidToken", err)
	}
}

func TestCallerFromTokenInfo(t *testing.T) {
	info := &auth.TokenInfo{
		UserID: "alice@macbook",
		Extra: map[string]any{
			"caller_agent": "claude-code",
		},
	}
	id := CallerFromTokenInfo(info)
	if id.User != "alice@macbook" {
		t.Errorf("User = %q, want %q", id.User, "alice@macbook")
	}
	if id.Agent != "claude-code" {
		t.Errorf("Agent = %q, want %q", id.Agent, "claude-code")
	}

	// nil info
	id = CallerFromTokenInfo(nil)
	if id.User != "" || id.Agent != "" {
		t.Error("nil info should return zero identity")
	}
}
