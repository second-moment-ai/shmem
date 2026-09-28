//go:build !windows

package mcpserver

import (
	"fmt"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// withWriteLock acquires an exclusive file lock for the DB directory,
// preventing concurrent write races on tree page files.
func withWriteLock(fn func() error) error {
	return withWriteLockScoped(RequestScope{}, fn)
}

// withWriteLockScoped acquires an exclusive file lock using scoped path resolution.
// The lock is released when fn returns. SQLite handles its own locking via WAL mode;
// this lock protects the non-atomic db.json + manifest + page file writes.
func withWriteLockScoped(scope RequestScope, fn func() error) error {
	path, err := GetDBPathScoped(scope)
	if err != nil {
		return err
	}

	release, err := flock.Lock(filepath.Join(path, ".lock"))
	if err != nil {
		return fmt.Errorf("write lock: %w", err)
	}
	defer release()
	return fn()
}
