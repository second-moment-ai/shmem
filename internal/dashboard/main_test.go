package dashboard

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/testcleanup"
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

// newTestServer is NewServer for a test. It closes the server's store
// cache when the test ends, before the test's temp directories are
// removed: the cache would otherwise recreate the store's directory
// (see testcleanup.BeforeTempDirs).
func newTestServer(t testing.TB, routingLLM, qaLLM llm.LLM) *Server {
	t.Helper()
	srv := NewServer(routingLLM, qaLLM, "")
	testcleanup.BeforeTempDirs(t, func() {
		if srv.dbCache != nil {
			_ = srv.dbCache.Close()
		}
	})
	return srv
}
