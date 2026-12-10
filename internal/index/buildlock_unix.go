//go:build !windows

package index

import (
	"errors"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// lockBuild takes the cross-process embedding build lock.
func lockBuild(path string) (func(), error) { return flock.Lock(path) }

// tryLockBuild takes the build lock without waiting. held reports that
// another holder has it; a nil release with held false means the lock can't
// be taken at all (say, a read-only store directory).
func tryLockBuild(path string) (release func(), held bool) {
	release, err := flock.Try(path)
	return release, errors.Is(err, flock.ErrHeld)
}
