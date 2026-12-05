//go:build !windows

package view

import (
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// TryLock takes the view maintainer's lock for the store in dir without
// waiting, so one maintainer runs at a time. It returns nil when another
// holds it, else the release function.
func TryLock(dir string) func() {
	return flock.TryLock(filepath.Join(dir, "view.lock"))
}
