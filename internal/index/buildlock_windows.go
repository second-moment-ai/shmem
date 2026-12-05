//go:build windows

package index

import "sync"

// buildMu stands in for the cross-process lock on Windows, where the flock
// package has no implementation: it serializes builds within one process.
var buildMu sync.Mutex

// lockBuild takes the embedding build lock (process-wide on Windows).
func lockBuild(string) (func(), error) {
	buildMu.Lock()
	return buildMu.Unlock, nil
}

// tryLockBuild takes the build lock without waiting; held reports that
// another holder has it.
func tryLockBuild(string) (release func(), held bool) {
	if !buildMu.TryLock() {
		return nil, true
	}
	return buildMu.Unlock, false
}
