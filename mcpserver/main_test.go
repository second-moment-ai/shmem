package mcpserver

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/testhome"
)

// TestMain points HOME at a scratch directory, so no test reaches the
// developer's real ~/.shmem: an ask_memory answer on a stdio server, for
// one, records the once-per-machine usage-reporting offer there. Tests
// that need a home of their own still set HOME themselves.
func TestMain(m *testing.M) {
	cleanup := testhome.Isolate()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
