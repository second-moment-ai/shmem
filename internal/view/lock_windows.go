//go:build windows

package view

import "sync"

var lockMu sync.Mutex

// TryLock takes the view maintainer's lock without waiting. On Windows it
// excludes only other maintainers in this process.
func TryLock(dir string) func() {
	if !lockMu.TryLock() {
		return nil
	}
	return lockMu.Unlock
}
