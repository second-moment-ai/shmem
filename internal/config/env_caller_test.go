package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// The global env file's old caller-agent default is skipped; any other
// value, and every other key, still loads.
func TestLoadSkipsLegacyCallerAgent(t *testing.T) {
	for _, c := range []struct {
		val, want string
		ignored   bool
	}{
		{"claude-code", "", true},
		{"my-agent", "my-agent", false},
	} {
		t.Run(c.val, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".env")
			if err := os.WriteFile(path, []byte("SHMEM_CALLER_AGENT="+c.val+"\nSHMEM_CALLER_USER=alice@example.com\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SHMEM_CALLER_AGENT", "")
			t.Setenv("SHMEM_CALLER_USER", "")
			legacyCallerAgentIgnored = false
			t.Cleanup(func() { legacyCallerAgentIgnored = false })

			if err := loadEnvFile(path, skipLegacyCallerAgent); err != nil {
				t.Fatal(err)
			}
			if got := os.Getenv("SHMEM_CALLER_AGENT"); got != c.want {
				t.Errorf("SHMEM_CALLER_AGENT = %q, want %q", got, c.want)
			}
			if got := os.Getenv("SHMEM_CALLER_USER"); got != "alice@example.com" {
				t.Errorf("SHMEM_CALLER_USER = %q, want it loaded", got)
			}
			if LegacyCallerAgentIgnored() != c.ignored {
				t.Errorf("LegacyCallerAgentIgnored() = %v, want %v", LegacyCallerAgentIgnored(), c.ignored)
			}
		})
	}
}

// LoadEnvFile, used for files other than the global one, skips nothing.
func TestLoadEnvFileKeepsCallerAgent(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("SHMEM_CALLER_AGENT=claude-code\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_CALLER_AGENT", "")
	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("SHMEM_CALLER_AGENT"); got != "claude-code" {
		t.Errorf("SHMEM_CALLER_AGENT = %q, want claude-code", got)
	}
}

// SetBeforeEnvFile tells a value from the shell from one the file set.
func TestSetBeforeEnvFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SHMEM_QA_PROVIDER=openai\nSHMEM_QA_MODEL=m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_QA_PROVIDER", "openai")
	t.Setenv("SHMEM_QA_MODEL", "")
	reset := func() { loadOnce, setBeforeEnvFile = sync.Once{}, nil }
	reset()
	t.Cleanup(reset)

	LoadShmemEnv()
	if !SetBeforeEnvFile("SHMEM_QA_PROVIDER") {
		t.Error("a provider set in the shell counts as the file's")
	}
	if os.Getenv("SHMEM_QA_MODEL") != "m" || SetBeforeEnvFile("SHMEM_QA_MODEL") {
		t.Error("a model only the file sets counts as the shell's")
	}
}
