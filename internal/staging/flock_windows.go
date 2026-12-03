//go:build windows

package staging

import (
	"strconv"
	"sync"
)

var scanMu sync.Mutex

// tryScanLock on Windows uses a process-level mutex — matches the
// fallback pattern in permissions/remotes. Cross-process safety isn't
// there, but neither is the production deployment.
func tryScanLock(root string) func() {
	if !scanMu.TryLock() {
		return nil
	}
	return scanMu.Unlock
}

var rulesMu sync.Mutex

// lockRules serializes rules-file writes within the process.
func lockRules(string) func() {
	rulesMu.Lock()
	return rulesMu.Unlock
}

var segmentMu sync.Map // "root\x00seg" -> *sync.Mutex

// trySegmentLock is tryScanLock for one segment of a replay, process-level
// like tryScanLock here.
func trySegmentLock(root string, seg int) func() {
	m, _ := segmentMu.LoadOrStore(root+"\x00"+strconv.Itoa(seg), &sync.Mutex{})
	mu := m.(*sync.Mutex)
	if !mu.TryLock() {
		return nil
	}
	return mu.Unlock
}
