//go:build windows

package pending

import "sync"

var (
	locksMu sync.Mutex
	locks   = map[string]*sync.Mutex{}
)

// Windows falls back to a process-level mutex per lock path, like the
// other packages' locks: no cross-process exclusion, but no production
// deployment there either.
func mutexFor(path string) *sync.Mutex {
	locksMu.Lock()
	defer locksMu.Unlock()
	mu, ok := locks[path]
	if !ok {
		mu = &sync.Mutex{}
		locks[path] = mu
	}
	return mu
}

func tryLock(path string) func() {
	mu := mutexFor(path)
	if !mu.TryLock() {
		return nil
	}
	return mu.Unlock
}

func lock(path string) (func(), error) {
	mu := mutexFor(path)
	mu.Lock()
	return mu.Unlock, nil
}
