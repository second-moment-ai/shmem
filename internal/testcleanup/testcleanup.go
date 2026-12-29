// Package testcleanup orders a test's cleanups around the removal of its
// temp directories.
package testcleanup

import "testing"

// BeforeTempDirs registers f to run when the test ends, before the
// directories t.TempDir made are removed, wherever in the test it is
// called. Like any cleanup, f runs after those registered later.
//
// It is for stopping whatever keeps working in a temp directory after
// the code under test has returned. A long-running process holds its
// stores in a db.Cache (the server's cache registry, a dashboard
// server), and the cache runs the store's idle ranking backfill, which
// opens the store on a handle of its own when it first gets to work and
// so creates the store's directory. Left running past the test, it does
// that while t.TempDir's cleanup removes the directory, which then fails
// with "directory not empty", or afterwards, which leaves the directory
// behind. Closing the cache stops the backfill and waits for it.
func BeforeTempDirs(t testing.TB, f func()) {
	t.Helper()
	// Cleanups run last-registered first, and the first TempDir call
	// registers the removal: make sure that comes before f.
	t.TempDir()
	t.Cleanup(f)
}
