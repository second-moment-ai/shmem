//go:build unix

package staging

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// SQLite creates the database and its -wal/-shm files under the umask,
// 0644 with the usual 022; they hold memory content, so they must end
// up 0600. The second open checks the -wal/-shm SQLite creates afresh.
func TestOpen_DataFilesAre0600UnderUmask(t *testing.T) {
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
	root := filepath.Join(t.TempDir(), "root")
	for i := 0; i < 2; i++ {
		db, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "db", "facts", "shmem.db")
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			info, err := os.Stat(p)
			if err != nil {
				if p == path {
					t.Fatal(err)
				}
				continue
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("open %d: %s has mode %#o, want 0600", i+1, filepath.Base(p), got)
			}
		}
		db.Close()
	}
}
