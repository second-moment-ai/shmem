package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/store"
)

// TestMain lifts the per-recall embedding budget and the ranking index's
// budgets: a benchmark measures a fully embedded and indexed store, not
// whatever a first recall managed to cover in its budget.
func TestMain(m *testing.M) {
	db.RecallEmbedBudget = 0
	store.RankIndexWriteBudget = 0
	store.RankIndexReadBudget = 0
	os.Exit(m.Run())
}
