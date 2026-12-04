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
	if _, ok := ReadMarker(dir); ok {
		t.Error("symlink to /dev/zero accepted")
	}

	fifoDir := t.TempDir()
	os.MkdirAll(filepath.Join(fifoDir, ".shmem"), 0o755)
	if err := syscall.Mkfifo(filepath.Join(fifoDir, ".shmem", "project"), 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	if _, ok := ReadMarker(fifoDir); ok {
		t.Error("FIFO accepted")
	}
}
