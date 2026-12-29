package mcpserver

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/testcleanup"
	"github.com/second-moment-ai/shmem/internal/testhome"
)

// TestMain points HOME at a scratch directory, so no test reaches the
// developer's real ~/.shmem: an ask_memory answer on a stdio server, for
// one, records the once-per-machine usage-reporting offer there. Tests
// that need a home of their own still set HOME themselves.
func TestMain(m *testing.M) {
	cleanup := testhome.Isolate()
	code := m.Run()
	if left := openCachePaths(); len(left) > 0 && code == 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %s\n", cachesLeftOpen(left))
		code = 1
	}
	ResetCacheForTests()
	cleanup()
	os.Exit(code)
}

// cacheClosers counts the running tests (a test and its subtests) that
// called closeCachesOnCleanup. The package's tests don't run in parallel.
var cacheClosers int

// closeCachesOnCleanup closes the process's cached stores when the test
// ends, before its temp directories are removed: a cached store outlives
// the request that opened it, and what it leaves running recreates the
// store's directory (see testcleanup.BeforeTempDirs). Every test that
// reaches a store through the cache calls it, directly or through its
// setup helper, before it starts a server or opens a store.
//
// A test that leaves a cache open fails the next test to call this, or
// the run.
func closeCachesOnCleanup(t testing.TB) {
	t.Helper()
	if left := openCachePaths(); len(left) > 0 && cacheClosers == 0 {
		ResetCacheForTests()
		t.Error(cachesLeftOpen(left))
	}
	cacheClosers++
	testcleanup.BeforeTempDirs(t, func() {
		cacheClosers--
		ResetCacheForTests()
	})
}

// openCachePaths lists the stores the cache registry holds open.
func openCachePaths() []string {
	r := globalCacheRegistry
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := make([]string, 0, len(r.entries))
	for p := range r.entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

func cachesLeftOpen(paths []string) string {
	return "a test left cached stores open; it needs closeCachesOnCleanup(t):\n\t" + strings.Join(paths, "\n\t")
}
