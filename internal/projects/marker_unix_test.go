//go:build !windows

package projects

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A marker that is a symlink to a device or a FIFO is refused without
// reading (or blocking on) it.
func TestReadMarkerRefusesSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".shmem"), 0o755)
	if err := os.Symlink("/dev/zero", filepath.Join(dir, ".shmem", "project")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMarker(dir); err == nil {
		t.Error("symlink to /dev/zero accepted")
	}

	fifoDir := t.TempDir()
	os.MkdirAll(filepath.Join(fifoDir, ".shmem"), 0o755)
	if err := syscall.Mkfifo(filepath.Join(fifoDir, ".shmem", "project"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	if _, err := ReadMarker(fifoDir); err == nil {
		t.Error("FIFO accepted")
	}
}

// fileOwnedBy is info with its owner replaced.
type fileOwnedBy struct {
	os.FileInfo
	uid uint32
}

func (f fileOwnedBy) Sys() any {
	st := *f.FileInfo.Sys().(*syscall.Stat_t)
	st.Uid = f.uid
	return &st
}

// Another user's marker is refused only in a directory others can
// write; a checkout someone else owns (a devcontainer's bind mount, a
// teammate's shared checkout) is trusted as before.
func TestPlantedByOther(t *testing.T) {
	other := uint32(os.Getuid() + 1)
	for _, tc := range []struct {
		mode os.FileMode
		uid  uint32
		want bool
	}{
		{0o777 | os.ModeSticky, other, true}, // /tmp
		{0o775, other, true},                 // group-writable shared dir
		{0o755, other, false},                // someone else's checkout
		{0o777, uint32(os.Getuid()), false},  // my own marker anywhere
	} {
		dir := t.TempDir()
		writeMarker(t, dir, "p")
		if err := os.Chmod(dir, tc.mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(dir, ".shmem", "project"))
		if err != nil {
			t.Fatal(err)
		}
		if got := plantedByOther(dir, fileOwnedBy{info, tc.uid}); got != tc.want {
			t.Errorf("dir %v, owner %d: plantedByOther = %v, want %v", tc.mode, tc.uid, got, tc.want)
		}
	}
}
