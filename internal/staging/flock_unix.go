//go:build !windows

package staging

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// tryScanLock takes a non-blocking exclusive flock on <root>/scan.lock.
// Returns a release func on success, nil when another scan holds it.
func tryScanLock(root string) func() {
	return flock.TryLock(filepath.Join(root, "scan.lock"))
}

// trySegmentLock is tryScanLock for one segment of a replay: segments
// run side by side, each one window at a time.
func trySegmentLock(root string, seg int) func() {
	return flock.TryLock(filepath.Join(root, fmt.Sprintf("replay-%d.lock", seg)))
}

// lockRules takes a blocking exclusive flock on <root>/.share-rules.lock,
// serializing rules-file writes. Best-effort: if the lock can't be taken
// the write goes ahead, still checked against its base version.
func lockRules(root string) func() {
	if err := os.MkdirAll(root, 0700); err != nil {
		return func() {}
	}
	release, err := flock.Lock(filepath.Join(root, ".share-rules.lock"))
	if err != nil {
		return func() {}
	}
	return release
}
