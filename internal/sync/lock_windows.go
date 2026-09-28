//go:build windows

package sync

import stdsync "sync"

var (
	locksMu stdsync.Mutex
	locks   = map[string]*stdsync.Mutex{}
)

// tryLock on Windows uses a process-level mutex per lock name — the
// same fallback the staging, permissions, and remotes locks use.
// Cross-process exclusion isn't there, but neither is the production
// deployment.
func tryLock(dir, name string) func() {
	locksMu.Lock()
	mu, ok := locks[name]
	if !ok {
		mu = &stdsync.Mutex{}
		locks[name] = mu
	}
	locksMu.Unlock()
	if !mu.TryLock() {
		return nil
	}
	return mu.Unlock
}
