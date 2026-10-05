//go:build unix

package accountdb

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The database and its WAL/SHM siblings hold every account's email and
// root; all three must be owner-only even under a permissive umask.
func TestOpenRestrictsFileModes(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)

	dir := t.TempDir()
	path := filepath.Join(dir, "auth.db")
	d, err := Open(path, filepath.Join(dir, "users"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Resolve(context.Background(), "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Errorf("stat %s: %v", filepath.Base(p), err)
			continue
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %#o, want 0600", filepath.Base(p), fi.Mode().Perm())
		}
	}
}
