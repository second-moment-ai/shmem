package db

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

var traceBase = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

// seedTraceStore inserts a mixed store: keyword-dense notes, user
// statements, unrelated filler, and facts tagged with metadata, an hour
// apart.
func seedTraceStore(t *testing.T, memDB *MemoryDB) {
	t.Helper()
	for i := range 60 {
		at := traceBase.Add(time.Duration(i) * time.Hour)
		src := types.SourceLLM
		var content string
		meta := map[string]string{}
		switch i % 5 {
		case 0:
			content = fmt.Sprintf("deploy note %d: the parquet pushdown rollout finished", i)
		case 1:
			src = types.SourceUser
			content = fmt.Sprintf("I currently work on the parquet reader, item %d", i)
		case 2:
			content = fmt.Sprintf("unrelated entry %d about lunch plans", i)
			meta["kind"] = "lunch"
		case 3:
			content = fmt.Sprintf("[tool] output %d: parquet parquet parquet rollout logs", i)
		case 4:
			src = types.SourceUser
			content = fmt.Sprintf("I moved to Lisbon and like hiking, entry %d", i)
		}
		if _, err := memDB.InsertFact(types.Fact{Content: content, Source: src, Timestamp: at, Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}
}

var traceQuestions = []string{
	"how did the parquet rollout go",
	"what did I do recently with parquet",
	"what happened yesterday",
	"parquet changes in the last 3 hours",
	"when did the pushdown rollout finish",
	"what do you know about me",
	"where do I currently live",
	"xyzzy nothing matches this",
}

type traceDBCase struct {
	name string
	open func(t *testing.T) *MemoryDB
}

func traceDBCases() []traceDBCase {
	return []traceDBCase{
		{"full scan", func(t *testing.T) *MemoryDB {
			memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { memDB.Close() })
			return memDB
		}},
		{"indexed", func(t *testing.T) *MemoryDB {
			cfg := DefaultMemoryConfig()
			cfg.FullScanThreshold = 5
			memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { memDB.Close() })
			return memDB
		}},
		{"indexed rrf", func(t *testing.T) *MemoryDB {
			cfg := DefaultMemoryConfig()
			cfg.FullScanThreshold = 5
			return newFusionDB(t, cfg, "lisbon", "hiking", "parquet")
		}},
		{"full scan rrf", func(t *testing.T) *MemoryDB {
			return newFusionDB(t, DefaultMemoryConfig(), "lisbon", "hiking")
		}},
		{"no keyword index", func(t *testing.T) *MemoryDB {
			cfg := DefaultMemoryConfig()
			cfg.EnableKeywordIndex = false
			memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { memDB.Close() })
			return memDB
		}},
	}
}

func traceOptionVariants() []struct {
	name string
	opts RecallOptions
} {
	demoteTools := func(f types.Fact) float64 {
		if len(f.Content) > 6 && f.Content[:6] == "[tool]" {
			return 0.25
		}
		return 1
	}
	return []struct {
		name string
		opts RecallOptions
	}{
		{"none", RecallOptions{}},
		{"window", RecallOptions{Since: traceBase.Add(10 * time.Hour), Before: traceBase.Add(30 * time.Hour)}},
		{"downweight", RecallOptions{Downweight: demoteTools}},
		{"meta", RecallOptions{Meta: types.MetaFilter{"kind": {"lunch"}}}},
		{"window+downweight", RecallOptions{Since: traceBase.Add(40 * time.Hour), Downweight: demoteTools}},
	}
}

func factIDs(facts []types.Fact) []types.FactID {
	ids := make([]types.FactID, len(facts))
	for i, f := range facts {
		ids[i] = f.ID
	}
	return ids
}

// Turning the trace on changes nothing about what Recall returns, on every
// retrieval path; the trace's final ranking up to the cut is exactly what
// was returned; and the trace is deterministic.
func TestRecallTraceDoesNotChangeResult(t *testing.T) {
	for _, dc := range traceDBCases() {
		t.Run(dc.name, func(t *testing.T) {
			memDB := dc.open(t)
			seedTraceStore(t, memDB)
			for _, q := range traceQuestions {
				for _, ov := range traceOptionVariants() {
					for _, maxFacts := range []int{3, 12} {
						for _, budget := range []int{0, 60} {
							name := fmt.Sprintf("%s/%s/max%d/budget%d", q, ov.name, maxFacts, budget)
							off, err := memDB.Recall(q, maxFacts, budget, ov.opts)
							if err != nil {
								t.Fatalf("%s: Recall off: %v", name, err)
							}
							onOpts := ov.opts
							onOpts.Trace = &RecallTrace{}
							on, err := memDB.Recall(q, maxFacts, budget, onOpts)
							if err != nil {
								t.Fatalf("%s: Recall on: %v", name, err)
							}
							if !slices.Equal(factIDs(off.Facts), factIDs(on.Facts)) {
								t.Fatalf("%s: trace changed the result:\noff %v\non  %v", name, factIDs(off.Facts), factIDs(on.Facts))
							}
							tr := onOpts.Trace
							if !slices.Equal(tr.Returned, factIDs(on.Facts)) {
								t.Errorf("%s: Returned %v, want %v", name, tr.Returned, factIDs(on.Facts))
							}
							if budget == 0 {
								n := min(tr.Cut, len(tr.Final.Items))
								var finalIDs []types.FactID
								for _, it := range tr.Final.Items[:n] {
									finalIDs = append(finalIDs, it.ID)
								}
								if !slices.Equal(finalIDs, factIDs(on.Facts)) {
									t.Errorf("%s: Final[:Cut] %v, want %v", name, finalIDs, factIDs(on.Facts))
								}
							}

							// Same input, same trace, byte for byte.
							again := ov.opts
							again.Trace = &RecallTrace{}
							if _, err := memDB.Recall(q, maxFacts, budget, again); err != nil {
								t.Fatal(err)
							}
							a, _ := json.Marshal(tr)
							b, _ := json.Marshal(again.Trace)
							if string(a) != string(b) {
								t.Errorf("%s: trace not deterministic:\n%s\n%s", name, a, b)
							}
						}
					}
				}
			}
		})
	}
}

// The recorded MATCH string and limit, sent to the store again, give back
// the recorded hits: they are what the keyword index queried with.
func TestRecallTraceKeywordMatch(t *testing.T) {
	for _, dc := range traceDBCases()[:3] {
		t.Run(dc.name, func(t *testing.T) {
			memDB := dc.open(t)
			seedTraceStore(t, memDB)
			opts := RecallOptions{Trace: &RecallTrace{}}
			if _, err := memDB.Recall("the parquet pushdown", 5, 0, opts); err != nil {
				t.Fatal(err)
			}
			kt := opts.Trace.Keyword
			if kt == nil {
				t.Fatal("no keyword trace")
			}
			if want := `"parquet" OR "pushdown"`; kt.Match != want {
				t.Errorf("Match = %q, want %q", kt.Match, want)
			}
			if kt.Limit != opts.Trace.PerIndexLimit {
				t.Errorf("Limit = %d, want PerIndexLimit %d", kt.Limit, opts.Trace.PerIndexLimit)
			}
			hits, err := memDB.Store.KeywordSearchIn(kt.Match, kt.Limit, store.TimeWindow{})
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) != kt.Total || len(hits) == 0 {
				t.Fatalf("store returned %d hits, trace recorded %d", len(hits), kt.Total)
			}
			for i, h := range hits {
				if kt.Hits[i].ID != h.ID || kt.Hits[i].BM25 != h.BM25 {
					t.Fatalf("hit %d: trace %v/%v, store %v/%v", i, kt.Hits[i].ID, kt.Hits[i].BM25, h.ID, h.BM25)
				}
			}
			if kt.Hits[0].Normalized != 1 {
				t.Errorf("best hit normalized to %v, want 1", kt.Hits[0].Normalized)
			}
			for _, h := range kt.Hits {
				want := max(h.Normalized, 0.002)
				if h.UserBoosted {
					want *= 2
				}
				if h.Score != want {
					t.Errorf("hit %s: score %v, want %v", h.ID, h.Score, want)
				}
			}
		})
	}
}

// TopK caps the per-stage lists but not their totals.
func TestRecallTraceTopK(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	seedTraceStore(t, memDB)
	opts := RecallOptions{Trace: &RecallTrace{TopK: 4}}
	if _, err := memDB.Recall("parquet rollout", 3, 0, opts); err != nil {
		t.Fatal(err)
	}
	tr := opts.Trace
	if !tr.FullScan || tr.Final.Total != 60 || len(tr.Final.Items) != 4 {
		t.Errorf("full scan %v, final total %d, items %d; want true, 60, 4", tr.FullScan, tr.Final.Total, len(tr.Final.Items))
	}
	if tr.Keyword.Total <= 4 || len(tr.Keyword.Hits) != 4 {
		t.Errorf("keyword total %d, hits %d; want >4, 4", tr.Keyword.Total, len(tr.Keyword.Hits))
	}
	if tr.FloorPadded != 60-tr.Keyword.Total {
		t.Errorf("floor padded %d, want %d", tr.FloorPadded, 60-tr.Keyword.Total)
	}
	if tr.TopK != 4 {
		t.Errorf("TopK reset to %d", tr.TopK)
	}
}
