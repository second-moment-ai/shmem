//go:build windows

package permissions

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var groupsLock sync.Mutex

func groupsPath(shmemRoot string) string {
	return filepath.Join(shmemRoot, "groups.json")
}

// withGroupsLock on Windows uses a process-level mutex as a fallback.
func withGroupsLock(shmemRoot string, fn func(path string) error) error {
	path := groupsPath(shmemRoot)

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create groups dir: %w", err)
	}

	// Touch lock file for consistency with Unix behavior.
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open groups lock: %w", err)
	}
	f.Close()

	groupsLock.Lock()
	defer groupsLock.Unlock()

	return fn(path)
}

var projectPermsLock sync.Mutex

// withProjectPermsLock on Windows uses a process-level mutex fallback
// (matches withGroupsLock; cross-process safety isn't there, but neither
// is the production deployment).
func withProjectPermsLock(projectPath string, fn func() error) error {
	if err := os.MkdirAll(projectPath, 0700); err != nil {
		return fmt.Errorf("create project dir: %w", err)
	}
	projectPermsLock.Lock()
	defer projectPermsLock.Unlock()
	return fn()
}
