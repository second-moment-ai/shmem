//go:build !windows

package flock

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// open creates path's directory (0700) and the lock file (0600).
func open(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
}

// Lock blocks until it holds an exclusive lock on path, returning the
// release func.
func Lock(path string) (func(), error) {
	f, err := open(path)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("acquire lock %s: %w", path, err)
	}
	return func() { f.Close() }, nil
}

// TryLock takes an exclusive lock on path without waiting. Returns the
// release func, or nil when someone else holds the lock (or the lock
// file cannot be opened).
func TryLock(path string) func() {
	f, err := open(path)
	if err != nil {
		return nil
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil
	}
	return func() { f.Close() }
}
