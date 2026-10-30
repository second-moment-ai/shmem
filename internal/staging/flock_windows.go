//go:build windows

package staging

import "sync"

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
