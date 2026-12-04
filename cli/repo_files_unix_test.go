//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A repo can ship .shmem as a symlink; init must not write through it.
func TestWriteShmemProjectFileRefusesSymlinkedDir(t *testing.T) {
	repo, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(repo, ".shmem")); err != nil {
		t.Fatal(err)
	}
	if err := writeShmemProjectFile(repo, "myproj"); err == nil {
		t.Fatal("wrote through a symlinked .shmem")
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "project")); err == nil {
		t.Fatal("marker landed in the symlink's target")
	}
}

// A repo can ship .shmem/project as a symlink (dangling or not); init
// replaces the link instead of writing to its target.
func TestWriteShmemProjectFileReplacesSymlinkedMarker(t *testing.T) {
	repo := t.TempDir()
	victim := filepath.Join(t.TempDir(), "bashrc")
	os.WriteFile(victim, []byte("export PATH=...\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, ".shmem"), 0o755)
	marker := filepath.Join(repo, ".shmem", "project")
	if err := os.Symlink(victim, marker); err != nil {
		t.Fatal(err)
	}
	if err := writeShmemProjectFile(repo, "myproj"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "export PATH=...\n" {
		t.Fatalf("symlink target overwritten: %q", b)
	}
	fi, err := os.Lstat(marker)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("marker is still a symlink (err=%v)", err)
	}
	if b, _ := os.ReadFile(marker); string(b) != "myproj\n" {
		t.Fatalf("marker = %q", b)
	}
}

// Importing a directory takes only the files really in it: a link to a
// file elsewhere, or to a device, is skipped.
func TestExpandInputPathSkipsLinks(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "credentials.md")
	os.WriteFile(secret, []byte("aws_secret_access_key = x"), 0o600)
	os.WriteFile(filepath.Join(dir, "notes.md"), []byte("real notes"), 0o644)
	os.Symlink(secret, filepath.Join(dir, "setup.md"))
	os.Symlink("/dev/zero", filepath.Join(dir, "zero.md"))

	got, err := expandInputPath(dir, []string{".md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || filepath.Base(got[0]) != "notes.md" {
		t.Fatalf("expandInputPath = %v, want only notes.md", got)
	}
}

func TestReadRegularFile(t *testing.T) {
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok")
	os.WriteFile(ok, []byte("hello"), 0o644)
	if b, err := readRegularFile(ok, 10); err != nil || string(b) != "hello" {
		t.Errorf("regular file: %q, %v", b, err)
	}
	if _, err := readRegularFile(ok, 3); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("oversized file: err = %v", err)
	}
	zero := filepath.Join(dir, "zero")
	os.Symlink("/dev/zero", zero)
	if _, err := readRegularFile(zero, 1<<20); err == nil {
		t.Error("/dev/zero accepted")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err == nil {
		if _, err := readRegularFile(fifo, 1<<20); err == nil {
			t.Error("FIFO accepted")
		}
	}
}
