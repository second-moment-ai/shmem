package sync

import (
	"fmt"
	"os"
	"testing"
)

// TestMain gives the package a shmem root of its own. Several tests here
// read the registry and the local-only list of the default root, and a
// read of an account's state brings an existing store up to date: run
// against a developer's real root, that migrated it under the release
// they have installed. A test that needs a root still sets its own.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "shmem-sync-test-root")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("SHMEM_ROOT", root)
	os.Unsetenv("SHMEM_DB_PATH")
	os.Unsetenv("SHMEM_TREE_PATH")
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}
