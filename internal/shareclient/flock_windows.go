//go:build windows

package shareclient

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// inProcess serializes this process's own callers; LockFileEx
// serializes processes. Windows file locks are held by a handle, and two
// handles in one process don't exclude each other.
var inProcess sync.Mutex

// withInboxLock runs fn holding an exclusive lock on the inbox's lock
// file.
func withInboxLock(fn func() error) error {
	path := inboxPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create share inbox dir: %w", err)
	}
	inProcess.Lock()
	defer inProcess.Unlock()

	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open share inbox lock: %w", err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol); err != nil {
		return fmt.Errorf("share inbox lock: %w", err)
	}
	defer windows.UnlockFileEx(h, 0, 1, 0, ol)
	return fn()
}
