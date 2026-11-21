package db

import (
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// RecallExperiment.FusionWeights: under rank fusion the user boost is lost
// (the keyword list enters by BM25 order) unless the setting puts it back,
// before the merge ("lists") or on the fused score ("fused"). "lists" also
// moves the caller's Downweight into the list order, so it is not applied a
// second time to the fused score. Under score fusion the setting changes
// nothing.
func TestRecallExperimentFusionWeights(t *testing.T) {
	// No embedding index: score fusion by default, rank fusion through
	// RecallExperiment.Fusion.
	memDB := newFusionDB(t, DefaultMemoryConfig())
	memDB.embeddingIndex = nil
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 20 {
		insertAt(t, memDB, "unrelated filler about the weather", base.Add(time.Duration(i)*time.Minute))
	}
	insert := func(content string, src types.Source, at time.Time) types.FactID {
		t.Helper()
		id, err := memDB.Insert(content, src, at, nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	tool := insert("parquet parquet output", types.SourceTool, base.Add(time.Hour))
	user := insert("parquet schema", types.SourceUser, base.Add(2*time.Hour))
	agent := insert("parquet layout", types.SourceLLM, base.Add(3*time.Hour))

	order := func(x *RecallExperiment, dw func(types.Fact) float64) ([]types.FactID, *RecallTrace) {
		t.Helper()
		tr := &RecallTrace{}
		res, err := memDB.Recall("parquet", 3, 0, RecallOptions{Experiment: x, Downweight: dw, Trace: tr})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Facts) == 0 {
			t.Fatal("no facts recalled")
		}
		// The ranking, not res.Facts (which is in time order).
		var ids []types.FactID
		for _, it := range tr.Final.Items {
			if it.ID == tool || it.ID == user || it.ID == agent {
				ids = append(ids, it.ID)
			}
		}
		return ids, tr
	}
	pos := func(ids []types.FactID, id types.FactID) int { return slices.Index(ids, id) }

	// Score fusion: the boost lifts the user fact above the denser tool hit.
	maxOrder, _ := order(nil, nil)
	if pos(maxOrder, user) > pos(maxOrder, tool) {
		t.Fatalf("score fusion: user fact below tool fact: %v", maxOrder)
	}
	for _, mode := range []string{FusionWeightsLists, FusionWeightsFused} {
		if got, _ := order(&RecallExperiment{FusionWeights: mode}, nil); !slices.Equal(got, maxOrder) {
			t.Errorf("score fusion, %s: order %v, want %v", mode, got, maxOrder)
		}
	}

	// Rank fusion without the setting: BM25 order, the boost is lost.
	rrf, _ := order(&RecallExperiment{Fusion: "rrf"}, nil)
	if pos(rrf, tool) > pos(rrf, user) {
		t.Fatalf("rank fusion: expected the denser tool hit first, got %v", rrf)
	}
	for _, mode := range []string{FusionWeightsLists, FusionWeightsFused} {
		got, _ := order(&RecallExperiment{Fusion: "rrf", FusionWeights: mode}, nil)
		if pos(got, user) > pos(got, tool) {
			t.Errorf("rank fusion, %s: user fact still below tool fact: %v", mode, got)
		}
	}

	// Downweight under "lists" acts on the keyword order and not again on
	// the fused score: the demoted tool fact falls below the assistant fact,
	// and the trace records no fused-score down-weighting.
	demoteTool := func(f types.Fact) float64 {
		if f.Source == types.SourceTool {
			return 0.25
		}
		return 1
	}
	got, tr := order(&RecallExperiment{Fusion: "rrf", FusionWeights: FusionWeightsLists}, demoteTool)
	if pos(got, agent) > pos(got, tool) {
		t.Errorf("lists with Downweight: tool fact above assistant fact: %v", got)
	}
	if tr.Downweight != nil {
		t.Errorf("lists: Downweight applied to the fused score too (%d changed)", tr.Downweight.ChangedTotal)
	}
	if _, tr := order(&RecallExperiment{Fusion: "rrf", FusionWeights: FusionWeightsFused}, demoteTool); tr.Downweight == nil {
		t.Errorf("fused: Downweight not applied to the fused score")
	}
}
