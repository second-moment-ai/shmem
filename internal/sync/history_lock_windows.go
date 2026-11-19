//go:build windows

package sync

import (
	"os"
	"path/filepath"
	stdsync "sync"

	"golang.org/x/sys/windows"
)

// historyInProcess guards the history lock within this process: Windows
// file locks belong to a handle, and two handles in one process don't
// exclude each other.
var historyInProcess stdsync.Mutex

// tryHistoryLock takes the history download's lock without waiting.
// Unlike tryLock's per-process fallback, it excludes other processes
// too (LockFileEx), because whether a download is running decides
// whether another process starts one. Returns nil when it is held.
func tryHistoryLock(dir string) func() {
	if !historyInProcess.TryLock() {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		historyInProcess.Unlock()
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, historyLockName), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		historyInProcess.Unlock()
		return nil
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		f.Close()
		historyInProcess.Unlock()
		return nil
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
		f.Close()
		historyInProcess.Unlock()
	}
}
