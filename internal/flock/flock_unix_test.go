//go:build !windows

package flock

import (
	"path/filepath"
	"testing"
)

func TestTryLockExcludesUntilReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.lock")
	release := TryLock(path)
	if release == nil {
		t.Fatal("first TryLock failed")
	}
	if TryLock(path) != nil {
		t.Fatal("second TryLock succeeded while the first held the lock")
	}
	release()
	again, err := Lock(path)
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	again()
}
