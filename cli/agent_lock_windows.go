//go:build windows

package cli

import "sync"

var agentsMu sync.Mutex

// Windows falls back to a process-level mutex, like the other packages'
// locks: no cross-process exclusion, but no production deployment there
// either.
func tryLockAgents(string) func() {
	if !agentsMu.TryLock() {
		return nil
	}
	return agentsMu.Unlock
}
