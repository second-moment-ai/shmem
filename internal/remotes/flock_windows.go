//go:build windows

package remotes

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// inProcess serializes this process's own callers; LockFileEx
// serializes processes. Both are needed: Windows file locks are held by
// a handle, and two handles in one process don't exclude each other
// the way callers here expect.
var inProcess sync.Mutex

// withLock holds an exclusive lock on remotes.json.lock across
// processes. A signed-in remote's refresh token rotates on every
// renewal, so concurrent shmem processes (hooks) must not interleave a
// load and a save.
func withLock(fn func() error) error {
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create remotes dir: %w", err)
	}
	inProcess.Lock()
	defer inProcess.Unlock()

	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open remotes lock: %w", err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol); err != nil {
		return fmt.Errorf("remotes lock: %w", err)
	}
	defer windows.UnlockFileEx(h, 0, 1, 0, ol)
	return fn()
}
