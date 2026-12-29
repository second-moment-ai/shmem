package db_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A small project's facts come back even when a large store's others match
// the question better, and nothing outside the projects does.
func TestRecall_Projects(t *testing.T) {
	for name, threshold := range map[string]int{"full scan": 10000, "index backed": 50} {
		t.Run(name, func(t *testing.T) {
			cfg := db.DefaultMemoryConfig()
			cfg.FullScanThreshold = threshold
			mdb, err := db.NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { mdb.Close() })
			add := func(content, project string) {
				t.Helper()
				if _, err := mdb.InsertFact(types.Fact{Content: content, Source: types.SourceLLM, Timestamp: time.Now(), Project: project}); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 200 {
				add(fmt.Sprintf("parquet pushdown rollout, parquet pushdown rollout: note %d", i), "elsewhere")
			}
			want := map[string]bool{}
			for _, p := range []string{"one", "two"} {
				c := "the parquet reader ships in project " + p
				want[c] = true
				add(c, p)
			}
			got, err := mdb.Recall("parquet pushdown rollout", 5, 0, db.RecallOptions{Projects: []string{"one", "two"}})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Facts) != 2 {
				t.Errorf("got %d facts, want the two in the projects", len(got.Facts))
			}
			for _, f := range got.Facts {
				if !want[f.Content] {
					t.Errorf("fact outside the projects: %q", f.Content)
				}
			}
		})
	}
}
