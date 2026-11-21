package db

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// RecallExperiment.Scope reaches every index, as a metadata filter does: the
// in-scope facts are found though fifty out-of-scope facts outrank them for
// keyword and embedding alike, and nothing out of scope comes back, from the
// indexes or from the temporal expansion around them. An empty scope matches
// nothing; a nil one is no restriction.
func TestRecallExperimentScope(t *testing.T) {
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
			insert := func(content, project string, ts time.Time) types.FactID {
				t.Helper()
				id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser,
					Timestamp: ts, Project: project, Metadata: map[string]string{}})
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			for i := range 50 {
				insert("parquet parquet note "+strings.Repeat("x ", i), "other", base.Add(time.Duration(i)*time.Minute))
			}
			in1 := insert("parquet schema change", "mine", base.Add(2*time.Hour))
			in2 := insert("columnar layout follow-up", "mine", base.Add(3*time.Hour))

			res, err := memDB.Recall("when did the parquet work happen", 5, 0,
				RecallOptions{Experiment: &RecallExperiment{Scope: []string{"mine"}}})
			if err != nil {
				t.Fatal(err)
			}
			got := map[types.FactID]bool{}
			for _, f := range res.Facts {
				if f.ID != in1 && f.ID != in2 {
					t.Errorf("returned out-of-scope %s", f.ID)
				}
				got[f.ID] = true
			}
			if !got[in1] || !got[in2] {
				t.Errorf("got %v, want both in-scope facts", res.Facts)
			}

			res, err = memDB.Recall("parquet", 5, 0, RecallOptions{Experiment: &RecallExperiment{Scope: []string{}}})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Facts) != 0 {
				t.Errorf("empty scope: got %d facts, want none", len(res.Facts))
			}

			plain, err := memDB.Recall("parquet", 5, 0)
			if err != nil {
				t.Fatal(err)
			}
			nilScope, err := memDB.Recall("parquet", 5, 0, RecallOptions{Experiment: &RecallExperiment{}})
			if err != nil {
				t.Fatal(err)
			}
			if len(plain.Facts) != len(nilScope.Facts) {
				t.Fatalf("nil scope: %d facts, want %d", len(nilScope.Facts), len(plain.Facts))
			}
			for i := range plain.Facts {
				if plain.Facts[i].ID != nilScope.Facts[i].ID {
					t.Errorf("nil scope: fact %d is %s, want %s", i, nilScope.Facts[i].ID, plain.Facts[i].ID)
				}
			}
		})
	}
}

// A scope alone leaves the per-index candidate pool as it is without one on
// the capped path; a metadata filter still widens it to windowCandidatePool.
func TestRecallExperimentScopeKeepsPool(t *testing.T) {
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 20 {
		if _, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: "parquet note " + strings.Repeat("x ", i),
			Source: types.SourceUser, Timestamp: base.Add(time.Duration(i) * time.Minute), Project: "mine",
			Metadata: map[string]string{"k": "v"}}); err != nil {
			t.Fatal(err)
		}
	}
	limit := func(opts RecallOptions) (int, bool) {
		t.Helper()
		tr := &RecallTrace{}
		opts.Trace = tr
		if _, err := memDB.Recall("parquet", 5, 0, opts); err != nil {
			t.Fatal(err)
		}
		return tr.PerIndexLimit, tr.Filtered
	}
	plain, _ := limit(RecallOptions{Experiment: &RecallExperiment{CappedPath: true}})
	scoped, filtered := limit(RecallOptions{Experiment: &RecallExperiment{CappedPath: true, Scope: []string{"mine"}}})
	if scoped != plain || filtered {
		t.Errorf("scope: per-index limit %d (filtered %v), want %d unfiltered", scoped, filtered, plain)
	}
	meta, filtered := limit(RecallOptions{Meta: types.MetaFilter{"k": {"v"}}, Experiment: &RecallExperiment{CappedPath: true}})
	if meta != windowCandidatePool || !filtered {
		t.Errorf("meta: per-index limit %d (filtered %v), want %d filtered", meta, filtered, windowCandidatePool)
	}
}
