package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
)

// TestMain lifts the per-recall embedding budget: a benchmark with an
// embedder configured measures a fully embedded store, not whatever a
// first recall managed to embed in its budget.
func TestMain(m *testing.M) {
	db.RecallEmbedBudget = 0
	os.Exit(m.Run())
}
