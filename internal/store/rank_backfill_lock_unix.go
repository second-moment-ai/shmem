//go:build !windows

package store

import (
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// lockRankBackfill takes the drain's lock on path, or returns nil when
// another process holds it.
func lockRankBackfill(path string) func() { return flock.TryLock(path) }

// rankBackfillRunning reports whether a drain of dir holds its lock.
func rankBackfillRunning(dir string) bool {
	release := flock.TryLock(filepath.Join(dir, rankBackfillLock))
	if release == nil {
		return true
	}
	release()
	return false
}
