package db_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A since/before filter must keep exactly the in-window facts of the
// unfiltered ranking, in the same order. The filter reads timestamps from
// the temporal index (or from SQLite without content when that index is
// off), so this pins it to the result of filtering fully loaded facts.
func TestRecallTimeFilterKeepsUnfilteredOrder(t *testing.T) {
	cases := []struct {
		name      string
		temporal  bool
		threshold int
	}{
		{"full scan", true, 10000},
		{"index backed", true, 50},
		{"temporal index off", false, 10000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := db.DefaultMemoryConfig()
			cfg.EnableTemporalIndex = tc.temporal
			cfg.FullScanThreshold = tc.threshold
			mdb, err := db.NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
			if err != nil {
				t.Fatalf("NewMemoryDB: %v", err)
			}
			t.Cleanup(func() { mdb.Close() })

			// Mixed zones: the filter compares instants, not wall clocks.
			east := time.FixedZone("east", 9*60*60)
			base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
			var deleted types.FactID
			for i := range 300 {
				ts := base.Add(time.Duration(i) * time.Hour)
				if i%3 == 0 {
					ts = ts.In(east)
				}
				content := fmt.Sprintf("rollout note %d about the parquet pushdown", i)
				if i%4 == 0 {
					content = fmt.Sprintf("unrelated entry %d on lunch plans", i)
				}
				id, err := mdb.Insert(content, types.SourceLLM, ts, nil)
				if err != nil {
					t.Fatalf("Insert: %v", err)
				}
				if i == 150 {
					deleted = id
				}
			}
			// Recall builds the indexes; deleting afterwards exercises an id
			// that ranked candidates no longer resolve.
			if _, err := mdb.Recall("warm", 1, 0); err != nil {
				t.Fatalf("Recall: %v", err)
			}
			if _, err := mdb.Delete(deleted); err != nil {
				t.Fatalf("Delete: %v", err)
			}

			const query = "parquet pushdown rollout"
			all, err := mdb.Recall(query, 1000, 0)
			if err != nil {
				t.Fatalf("Recall unfiltered: %v", err)
			}

			windows := []db.RecallOptions{
				{Since: base.Add(200 * time.Hour)},
				{Before: base.Add(40 * time.Hour)},
				{Since: base.Add(100 * time.Hour), Before: base.Add(180 * time.Hour)},
			}
			for _, w := range windows {
				var want []types.FactID
				for _, f := range all.Facts {
					if !w.Since.IsZero() && f.Timestamp.Before(w.Since) {
						continue
					}
					if !w.Before.IsZero() && f.Timestamp.After(w.Before) {
						continue
					}
					if len(want) < 10 {
						want = append(want, f.ID)
					}
				}
				if len(want) == 0 {
					t.Fatalf("window %+v: fixture has no in-window matches", w)
				}

				got, err := mdb.Recall(query, 10, 0, w)
				if err != nil {
					t.Fatalf("Recall filtered: %v", err)
				}
				if len(got.Facts) != len(want) {
					t.Fatalf("window %+v: got %d facts, want %d", w, len(got.Facts), len(want))
				}
				for i, f := range got.Facts {
					if f.ID == deleted {
						t.Fatalf("window %+v: returned deleted fact %s", w, f.ID)
					}
					if f.ID != want[i] {
						t.Fatalf("window %+v: position %d is %s, want %s", w, i, f.ID, want[i])
					}
				}
			}
		})
	}
}
