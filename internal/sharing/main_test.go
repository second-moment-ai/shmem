package sharing

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/testhome"
)

// TestMain keeps the suite off the developer's real ~/.shmem and off a
// SHMEM_ROOT or SHMEM_DB_PATH from their shell, which the end-to-end
// tests' local stores would otherwise open.
func TestMain(m *testing.M) {
	cleanup := testhome.Isolate()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
