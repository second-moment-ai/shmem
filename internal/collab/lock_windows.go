//go:build windows

package collab

import "sync"

var inProcess sync.Mutex

// lockState is in-process only on Windows: the prototype does not
// guard the state file across processes there.
func lockState(string) (func(), error) {
	inProcess.Lock()
	return inProcess.Unlock, nil
}
