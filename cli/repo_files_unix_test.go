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

	got, _, err := expandInputPath(dir, []string{".md"})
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

// init with no name stops at a marker it won't use, rather than
// replacing what the team committed with a name guessed from the folder.
func TestExistingMarkerRefusedStopsInit(t *testing.T) {
	repo := t.TempDir()
	os.MkdirAll(filepath.Join(repo, ".shmem"), 0o755)
	os.WriteFile(filepath.Join(repo, ".shmem", "project"), []byte("team/../x\n"), 0o644)
	if _, err := existingMarker(repo); err == nil {
		t.Fatal("refused marker: want an error")
	}
	if name, err := existingMarker(t.TempDir()); err != nil || name != "" {
		t.Fatalf("no marker: %q, %v", name, err)
	}
}

// A link inside the imported folder to a file also inside it (a stow-
// or sync-linked notes folder) is imported; a symlinked file named
// directly, as find | xargs passes them, is skipped and reported; a
// symlinked folder named directly is walked at its target.
func TestExpandInputPathLinkRules(t *testing.T) {
	notes := t.TempDir()
	os.MkdirAll(filepath.Join(notes, "real"), 0o755)
	os.WriteFile(filepath.Join(notes, "real", "a.md"), []byte("a"), 0o644)
	os.Symlink(filepath.Join(notes, "real", "a.md"), filepath.Join(notes, "linked.md"))
	secret := filepath.Join(t.TempDir(), "credentials.md")
	os.WriteFile(secret, []byte("secret"), 0o600)
	os.Symlink(secret, filepath.Join(notes, "setup.md"))

	paths, skipped, err := expandInputPath(notes, []string{".md"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range paths {
		names = append(names, filepath.Base(p))
	}
	if strings.Join(names, ",") != "linked.md,a.md" && strings.Join(names, ",") != "a.md,linked.md" {
		t.Errorf("paths = %v, want linked.md and a.md", names)
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], "setup.md") {
		t.Errorf("skipped = %v, want setup.md", skipped)
	}

	// Named directly (find | xargs): skipped, with its target.
	paths, skipped, err = expandInputPath(filepath.Join(notes, "setup.md"), []string{".md"})
	if err != nil || len(paths) != 0 || len(skipped) != 1 {
		t.Errorf("named symlinked file: paths=%v skipped=%v err=%v", paths, skipped, err)
	}

	// A symlinked folder named directly is walked at its target.
	link := filepath.Join(t.TempDir(), "vault")
	os.Symlink(filepath.Join(notes, "real"), link)
	paths, _, err = expandInputPath(link, []string{".md"})
	if err != nil || len(paths) != 1 || filepath.Base(paths[0]) != "a.md" {
		t.Errorf("symlinked folder: paths=%v err=%v", paths, err)
	}
}
