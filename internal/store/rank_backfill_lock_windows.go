//go:build windows

package store

import (
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// rankBackfillLocks reports whether lockRankBackfill excludes other
// drains; it does here, as with flock on Unix.
const rankBackfillLocks = true

// rankLockInProcess holds one mutex per lock path, so two goroutines of
// one process exclude each other as flock does on Unix; LockFileEx then
// excludes other processes. A background build relies on both: two
// processes building one store would trade the write lock between their
// big batches and starve other writers.
var rankLockInProcess sync.Map // path -> *sync.Mutex

// lockRankBackfill takes the drain's lock on path, or returns nil when
// another holder has it. A lock file that can't be opened warns once and
// counts as free, as on Unix.
func lockRankBackfill(path string) func() {
	mv, _ := rankLockInProcess.LoadOrStore(path, new(sync.Mutex))
	mu := mv.(*sync.Mutex)
	if !mu.TryLock() {
		return nil
	}
	f, err := openRankLock(path)
	if err != nil {
		mu.Unlock()
		warnLockOnce.Do(func() { warn.Warnf("store", "rank backfill lock %s: %v (working without it)", path, err) })
		return func() {}
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		f.Close()
		mu.Unlock()
		return nil
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
		f.Close()
		mu.Unlock()
	}
}

func openRankLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
}

var warnLockOnce sync.Once

// rankBackfillRunning reports whether a drain of dir holds its lock.
func rankBackfillRunning(dir string) bool {
	release := lockRankBackfill(filepath.Join(dir, rankBackfillLock))
	if release == nil {
		return true
	}
	release()
	return false
}
