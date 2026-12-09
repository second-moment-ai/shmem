//go:build !windows

package store

import (
	"errors"
	"path/filepath"
	"sync"

	"github.com/second-moment-ai/shmem/internal/flock"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// rankBackfillLocks reports whether lockRankBackfill excludes other
// drains; without it a drain leaves the request stamp in place.
const rankBackfillLocks = true

// lockRankBackfill takes the drain's lock on path, or returns nil when
// another process holds it. A lock file that can't be opened (a store
// directory this user can't write) warns once and counts as free, so the
// background doesn't stall on it.
func lockRankBackfill(path string) func() {
	release, err := flock.Try(path)
	switch {
	case err == nil:
		return release
	case errors.Is(err, flock.ErrHeld):
		return nil
	default:
		warnLockOnce.Do(func() { warn.Warnf("store", "rank backfill lock %s: %v (working without it)", path, err) })
		return func() {}
	}
}

var warnLockOnce sync.Once

// rankBackfillRunning reports whether a drain of dir holds its lock.
func rankBackfillRunning(dir string) bool {
	release := lockRankBackfill(filepath.Join(dir, rankBackfillLock))
	if release == nil {
		return true
	}
	release()
	return false
}
