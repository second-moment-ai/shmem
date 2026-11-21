package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

func TestHostedDirHonorsShmemRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	dir, err := hostedDir("pending")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "pending"); dir != want {
		t.Errorf("hostedDir = %s, want %s", dir, want)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Errorf("hostedDir did not create %s", dir)
	}
}

func TestHostedDirDefaultsToHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", "") // empty means unset
	dir, err := hostedDir(".sync")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".shmem", ".sync"); dir != want {
		t.Errorf("hostedDir = %s, want %s", dir, want)
	}
}

func TestRemoteLabel(t *testing.T) {
	for _, c := range []struct {
		r    remotes.Remote
		want string
	}{
		{remotes.Remote{Name: "memory.example.com", URL: "https://memory.example.com/mcp"}, "memory.example.com"},
		{remotes.Remote{Name: "work", URL: "https://memory.example.com/mcp"}, "work (memory.example.com)"},
	} {
		if got := remoteLabel(c.r); got != c.want {
			t.Errorf("remoteLabel(%+v) = %q, want %q", c.r, got, c.want)
		}
	}
}
