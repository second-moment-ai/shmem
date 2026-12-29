package servermain

import (
	"os"
	"testing"
)

// TestMain clears a SHMEM_ROOT or database path from the developer's
// shell, which a test that sets none would otherwise open. HOME is left
// alone: tests here build the binaries with `go build`, which keeps its
// caches under it.
func TestMain(m *testing.M) {
	for _, k := range []string{"SHMEM_ROOT", "SHMEM_DB_PATH", "SHMEM_TREE_PATH"} {
		os.Unsetenv(k)
	}
	os.Exit(m.Run())
}
