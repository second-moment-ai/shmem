//go:build !windows

package sync

import (
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// tryLock takes a non-blocking exclusive flock on <dir>/<name>.
// Returns a release func on success, nil when someone else holds it.
func tryLock(dir, name string) func() {
	return flock.TryLock(filepath.Join(dir, name))
}
