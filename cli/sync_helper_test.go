package cli

import (
	"os"
	"path/filepath"
	"testing"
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
