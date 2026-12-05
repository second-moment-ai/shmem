package sqlitedrv

import (
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// RestrictFileModes chmods a SQLite database and its -wal/-shm siblings to
// 0600. SQLite creates them under the process umask, typically 022, which
// yields 0644; once the main file is 0600, SQLite gives the -wal and -shm
// files it creates later the same mode. Call it after the first statement,
// so the files exist. Best-effort: a filesystem without chmod support
// warns and continues.
func RestrictFileModes(dbPath string) {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			continue // -wal/-shm may not exist yet; nothing to tighten
		}
		if info.Mode().Perm() == 0600 {
			continue
		}
		if err := os.Chmod(p, 0600); err != nil {
			warn.Warnf("store", "could not restrict %s to 0600 (currently %#o): %v",
				filepath.Base(p), info.Mode().Perm(), err)
		}
	}
}
