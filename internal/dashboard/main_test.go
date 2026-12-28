package dashboard

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/testhome"
)

// TestMain keeps the suite off the developer's real ~/.shmem: the
// overview's project list reads the account database under SHMEM_ROOT,
// which the tests' SHMEM_TREE_PATH does not move.
func TestMain(m *testing.M) {
	cleanup := testhome.Isolate()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
