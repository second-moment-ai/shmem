//go:build windows

package projects

import "sync"

var localOnlyMu sync.Mutex

// lockLocalOnly serializes changes to the local-only list within this
// process; Windows has no flock, as for the other per-root locks here.
func lockLocalOnly() (func(), error) {
	localOnlyMu.Lock()
	return localOnlyMu.Unlock, nil
}
