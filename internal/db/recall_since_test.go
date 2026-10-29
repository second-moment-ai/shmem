package db_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A since/before filter returns only in-window facts, never a deleted one,
// and leads with the best in-window match. Each index applies the window
// before its own top-N cut, so the order below the top can differ from
// filtering the unfiltered ranking: temporal expansion now anchors on
// in-window hits.
func TestRecallTimeFilterReturnsInWindowFacts(t *testing.T) {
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
				// Distinct lengths give distinct BM25 scores, so "best
				// match" is well defined (SQL LIMIT keeps an arbitrary subset
				// of tied scores).
				content := fmt.Sprintf("rollout note %d about the parquet pushdown%s", i, strings.Repeat(" filler", i))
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
				win := store.TimeWindow{Since: w.Since, Before: w.Before}
				var best types.FactID
				inWindow := 0
				for _, f := range all.Facts {
					if win.Contains(f.Timestamp) {
						if best == "" {
							best = f.ID
						}
						inWindow++
					}
				}
				if best == "" {
					t.Fatalf("window %+v: fixture has no in-window matches", w)
				}

				got, err := mdb.Recall(query, 10, 0, w)
				if err != nil {
					t.Fatalf("Recall filtered: %v", err)
				}
				if want := min(10, inWindow); len(got.Facts) != want {
					t.Fatalf("window %+v: got %d facts, want %d", w, len(got.Facts), want)
				}
				if got.Facts[0].ID != best {
					t.Fatalf("window %+v: first fact is %s, want best in-window match %s", w, got.Facts[0].ID, best)
				}
				for _, f := range got.Facts {
					if f.ID == deleted {
						t.Fatalf("window %+v: returned deleted fact %s", w, f.ID)
					}
					if !win.Contains(f.Timestamp) {
						t.Fatalf("window %+v: returned out-of-window fact %s at %s", w, f.ID, f.Timestamp)
					}
				}
			}
		})
	}
}
