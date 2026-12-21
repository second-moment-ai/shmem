//go:build windows

package scope

import "sync"

var mu sync.Mutex

// lock serializes changes to the list within this process; Windows has
// no flock, as for the other per-root locks.
func lock() (func(), error) {
	mu.Lock()
	return mu.Unlock, nil
}
