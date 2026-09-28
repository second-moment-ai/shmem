//go:build windows

package mcpserver

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// processLock is a fallback for Windows where flock is unavailable.
// Protects against concurrent writes within the same process only.
var processLock sync.Mutex

// withWriteLock on Windows uses a process-level mutex as a fallback.
func withWriteLock(fn func() error) error {
	return withWriteLockScoped(RequestScope{}, fn)
}

// withWriteLockScoped on Windows uses a process-level mutex as a fallback.
// Cross-process locking is not supported; for multi-process safety,
// use STDIO transport (which is sequential by design).
func withWriteLockScoped(scope RequestScope, fn func() error) error {
	path, err := GetDBPathScoped(scope)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}

	// Touch a .lock file for consistency with Unix behavior.
	lockPath := filepath.Join(path, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	f.Close()

	processLock.Lock()
	defer processLock.Unlock()

	return fn()
}
