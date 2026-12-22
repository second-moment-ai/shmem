package benchmarks

import (
	"fmt"
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/store"
)

// TestMain lifts the per-recall embedding budget and the ranking index's
// write budget: a benchmark measures a fully embedded and indexed store,
// not whatever a first recall or a write managed to cover in its budget.
// It also refuses an unknown SHMEM_BENCH_RETRIEVAL before anything runs.
func TestMain(m *testing.M) {
	db.RecallEmbedBudget = 0
	store.RankIndexWriteBudget = 0
	if v := os.Getenv(retrievalEnv); !validRetrievalMode(v) {
		fmt.Fprintf(os.Stderr, "%s=%q: want %s, %s or %s\n", retrievalEnv, v,
			retrievalDirect, retrievalPipeline, retrievalPipelineOwnBudget)
		os.Exit(2)
	}
	os.Exit(m.Run())
}
