//go:build !windows

package staging

import (
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// tryScanLock takes a non-blocking exclusive flock on <root>/scan.lock.
// Returns a release func on success, nil when another scan holds it.
func tryScanLock(root string) func() {
	return flock.TryLock(filepath.Join(root, "scan.lock"))
}
