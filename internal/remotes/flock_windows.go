//go:build windows

package remotes

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var windowsLock sync.Mutex

// withLock on Windows uses a process-level mutex as a fallback —
// matches the pattern in permissions/flock_windows.go. Cross-process
// safety isn't there, but neither is the production deployment.
func withLock(fn func() error) error {
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create remotes dir: %w", err)
	}

	// Touch lock file for parity with Unix behavior.
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open remotes lock: %w", err)
	}
	f.Close()

	windowsLock.Lock()
	defer windowsLock.Unlock()

	return fn()
}
