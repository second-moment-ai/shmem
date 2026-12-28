// Package testhome keeps a test binary off the developer's real ~/.shmem.
//
// Pointing a test's store somewhere else with SHMEM_DB_PATH moves only the
// facts: the account's own database (the project registry, the share log,
// staging) stays under SHMEM_ROOT, ~/.shmem by default, and opening it
// brings it up to the test binary's schema. A suite run from a branch with
// a newer schema can so upgrade the developer's real store, after which
// the installed, older shmem refuses it and every capture fails until the
// next upgrade.
package testhome

import (
	"fmt"
	"os"
)

// Isolate points HOME (and USERPROFILE) at a new scratch directory and
// clears the variables that name a shmem root or store, for the whole test
// binary. Call it first in TestMain; it returns a function removing the
// directory. Tests that need a home or store of their own still set it.
func Isolate() func() {
	home, err := os.MkdirTemp("", "shmem-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testhome:", err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	for _, k := range []string{"SHMEM_ROOT", "SHMEM_DB_PATH", "SHMEM_TREE_PATH"} {
		os.Unsetenv(k)
	}
	return func() { os.RemoveAll(home) }
}
