package db

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A metadata filter reaches every index: the matching facts are found though
// fifty unfiltered facts outrank them for keyword and embedding alike, and
// nothing outside the filter comes back, from either the indexes or the
// temporal expansion around them.
func TestRecallMetaFilter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold int
	}{
		{"index-backed", 10},
		{"full scan", 100000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultMemoryConfig()
			cfg.FullScanThreshold = tc.threshold
			memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { memDB.Close() })
			memDB.embeddingIndex = index.NewPersistentEmbeddingIndex(topicEmbedder{[]string{"parquet", "columnar"}}, memDB.Store)

			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for i := range 50 {
				if _, err := memDB.Insert("parquet parquet note "+strings.Repeat("x ", i), types.SourceUser,
					base.Add(time.Duration(i)*time.Minute), map[string]string{"branch": "main"}); err != nil {
					t.Fatal(err)
				}
			}
			dev1, err := memDB.Insert("parquet schema change", types.SourceUser, base.Add(2*time.Hour),
				map[string]string{"branch": "dev", "thread": "t1"})
			if err != nil {
				t.Fatal(err)
			}
			dev2, err := memDB.Insert("columnar layout follow-up", types.SourceUser, base.Add(3*time.Hour),
				map[string]string{"branch": "dev", "thread": "t2"})
			if err != nil {
				t.Fatal(err)
			}

			// "when" makes the query temporal, so expansion pulls in
			// time neighbours of the top hits; those must be filtered too.
			res, err := memDB.Recall("when did the parquet work happen", 5, 0,
				RecallOptions{Meta: types.MetaFilter{"branch": {"dev"}}})
			if err != nil {
				t.Fatal(err)
			}
			got := map[types.FactID]bool{}
			for _, f := range res.Facts {
				if f.Metadata["branch"] != "dev" {
					t.Errorf("returned %s with branch %q", f.ID, f.Metadata["branch"])
				}
				got[f.ID] = true
			}
			if !got[dev1] || !got[dev2] {
				t.Errorf("got %v, want both dev facts", res.Facts)
			}

			res, err = memDB.Recall("parquet", 5, 0,
				RecallOptions{Meta: types.MetaFilter{"thread": {"t2"}}})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Facts) != 1 || res.Facts[0].ID != dev2 {
				t.Errorf("thread t2: got %v, want only %s", res.Facts, dev2)
			}
		})
	}
}
