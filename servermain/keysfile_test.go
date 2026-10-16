package servermain

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeysFilePath(t *testing.T) {
	root := t.TempDir()
	want := filepath.Join(root, "keys.json")

	t.Setenv("SHMEM_KEYS_FILE", "")
	if got, err := keysFilePath(root); err != nil || got != "" {
		t.Errorf("no keys.json: (%q, %v), want (\"\", nil)", got, err)
	}

	if err := os.WriteFile(want, []byte(`{"keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := keysFilePath(root); err != nil || got != want {
		t.Errorf("keys.json present: (%q, %v), want %q", got, err, want)
	}

	// A leftover SHMEM_KEYS_FILE naming the same file is harmless.
	t.Setenv("SHMEM_KEYS_FILE", want)
	if got, err := keysFilePath(root); err != nil || got != want {
		t.Errorf("matching SHMEM_KEYS_FILE: (%q, %v), want %q", got, err, want)
	}

	// One naming any other file must stop the server: ignoring it could
	// leave a deployment that relied on it with no auth at all.
	t.Setenv("SHMEM_KEYS_FILE", filepath.Join(t.TempDir(), "keys.json"))
	if _, err := keysFilePath(root); err == nil {
		t.Error("SHMEM_KEYS_FILE pointing elsewhere: want an error")
	}
}
