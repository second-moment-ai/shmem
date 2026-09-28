package sync

import (
	"os"
	"path/filepath"
	"testing"
)

// stageRemote writes a remotes.json with one default remote and,
// when account is non-empty, a .sync/state.json caching that account
// for the remote's URL.
func stageRemote(t *testing.T, root, url, account string) {
	t.Helper()
	remotesJSON := `{"version":1,"default":"origin","remotes":{"origin":{"url":"` + url + `","token":"tok"}}}`
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(remotesJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if account == "" {
		return
	}
	syncDir := filepath.Join(root, ".sync")
	if err := os.MkdirAll(syncDir, 0700); err != nil {
		t.Fatal(err)
	}
	stateJSON := `{"remote_url":"` + url + `","account":"` + account + `"}`
	if err := os.WriteFile(filepath.Join(syncDir, "state.json"), []byte(stateJSON), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCachedAccount(t *testing.T) {
	t.Run("no remote configured", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("SHMEM_ROOT", root)
		if got := CachedAccount(""); got != "" {
			t.Fatalf("CachedAccount with no remote = %q, want empty", got)
		}
	})

	t.Run("cached account for the default remote", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("SHMEM_ROOT", root)
		stageRemote(t, root, "https://shmem.example.com/mcp", "dan@example.com")
		if got := CachedAccount(""); got != "dan@example.com" {
			t.Fatalf("CachedAccount = %q, want dan@example.com", got)
		}
	})

	t.Run("remote configured but account never learned", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("SHMEM_ROOT", root)
		stageRemote(t, root, "https://shmem.example.com/mcp", "")
		if got := CachedAccount(""); got != "" {
			t.Fatalf("CachedAccount with unpopulated cache = %q, want empty", got)
		}
	})

	t.Run("stale state from a different server", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("SHMEM_ROOT", root)
		stageRemote(t, root, "https://old.example.com/mcp", "dan@example.com")
		// Point the remote somewhere else; the cached account is for
		// the old URL and must not leak across servers.
		remotesJSON := `{"version":1,"default":"origin","remotes":{"origin":{"url":"https://new.example.com/mcp","token":"tok"}}}`
		if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(remotesJSON), 0600); err != nil {
			t.Fatal(err)
		}
		if got := CachedAccount(""); got != "" {
			t.Fatalf("CachedAccount across servers = %q, want empty", got)
		}
	})
}
