//go:build !windows

package permissions

import (
	"fmt"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// groupsPath returns the path to groups.json within the shmem root.
func groupsPath(shmemRoot string) string {
	return filepath.Join(shmemRoot, "groups.json")
}

// withGroupsLock acquires an exclusive flock on groups.json.lock and runs fn
// with the groups.json path. The lock is released when fn returns.
func withGroupsLock(shmemRoot string, fn func(path string) error) error {
	path := groupsPath(shmemRoot)
	release, err := flock.Lock(path + ".lock")
	if err != nil {
		return fmt.Errorf("groups lock: %w", err)
	}
	defer release()
	return fn(path)
}

// withProjectPermsLock serializes read-modify-write of a project's
// .permissions.json (the multi-grant Grants list). Without it, two
// concurrent share/unshare calls on the same project each load, mutate,
// and save their own snapshot, and the last writer silently drops the
// other's grant change.
func withProjectPermsLock(projectPath string, fn func() error) error {
	release, err := flock.Lock(filepath.Join(projectPath, ".permissions.json.lock"))
	if err != nil {
		return fmt.Errorf("project perms lock: %w", err)
	}
	defer release()
	return fn()
}
