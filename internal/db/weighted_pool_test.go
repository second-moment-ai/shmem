package db

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// seedWeightedPool fills a store where tool output crowds the keyword
// pool: dense tool matches first, then shorter notes and user turns that
// match less strongly, then a long tail of weak tool matches.
func seedWeightedPool(t *testing.T) *MemoryDB {
	t.Helper()
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = 10000
	m, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(content string, src types.Source) {
		at = at.Add(time.Minute)
		if _, err := m.Insert(content, src, at, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 60 {
		add(fmt.Sprintf("parquet rollout parquet rollout parquet rollout log line %d", i), types.SourceTool)
	}
	for i := range 15 {
		add(fmt.Sprintf("note %d: the parquet rollout waits for the schema review and the backfill", i), types.SourceLLM)
	}
	for i := range 5 {
		add(fmt.Sprintf("can we hold the parquet change until the review lands %d", i), types.SourceUser)
	}
	for i := range 200 {
		add(fmt.Sprintf("parquet %d %s", i, strings.Repeat("unrelated output text ", 30)), types.SourceTool)
	}
	return m
}

func demoteTool(f types.Fact) float64 {
	if f.Source == types.SourceTool {
		return 0.25
	}
	return 1
}

// WeightedPool keeps the top N keyword hits by score times the
// down-weight, exactly; off, the pool is the top N by score.
func TestRecallWeightedPool(t *testing.T) {
	m := seedWeightedPool(t)
	q := "parquet rollout"
	const n = 10
	run := func(x *RecallExperiment) (*RecallTrace, types.RecallResult) {
		tr := &RecallTrace{TopK: 1 << 20}
		res, err := m.Recall(q, 5, 0, RecallOptions{Downweight: demoteTool, Trace: tr, Experiment: x})
		if err != nil {
			t.Fatal(err)
		}
		return tr, res
	}
	sources := func(ids []types.FactID) map[types.FactID]types.Source {
		facts, err := m.Store.GetMany(ids)
		if err != nil {
			t.Fatal(err)
		}
		out := map[types.FactID]types.Source{}
		for _, f := range facts {
			out[f.ID] = f.Source
		}
		return out
	}

	// Every match, scored: the reference for an exact cut.
	all, _ := run(&RecallExperiment{CappedPath: true, NoRecency: true, CandidateLimit: 100000})
	var ids []types.FactID
	for _, h := range all.Keyword.Hits {
		ids = append(ids, h.ID)
	}
	src := sources(ids)
	type kv struct {
		id  types.FactID
		key float64
		pos int
	}
	var ref []kv
	for i, h := range all.Keyword.Hits {
		w := 1.0
		if src[h.ID] == types.SourceTool {
			w = 0.25
		}
		ref = append(ref, kv{h.ID, h.Score * w, i})
	}
	sort.SliceStable(ref, func(a, b int) bool { return ref[a].key > ref[b].key })
	want := map[types.FactID]bool{}
	for _, r := range ref[:n] {
		want[r.id] = true
	}
	if len(ref) <= 4*n {
		t.Fatalf("store too small to need a deeper read: %d matches", len(ref))
	}

	off, offRes := run(&RecallExperiment{CappedPath: true, NoRecency: true, CandidateLimit: n})
	on, onRes := run(&RecallExperiment{CappedPath: true, NoRecency: true, CandidateLimit: n, WeightedPool: true})

	for _, h := range off.Keyword.Hits {
		if src[h.ID] != types.SourceTool {
			t.Fatalf("setup: the unweighted pool should be all tool output, has %s", src[h.ID])
		}
	}
	if off.Keyword.Depth != 0 {
		t.Fatalf("off: depth %d, want 0", off.Keyword.Depth)
	}
	if on.Keyword.Total != n || len(on.Keyword.Hits) != n {
		t.Fatalf("on: pool %d (%d hits), want %d", on.Keyword.Total, len(on.Keyword.Hits), n)
	}
	if on.Keyword.Depth <= n {
		t.Fatalf("on: depth %d, want a read deeper than the pool", on.Keyword.Depth)
	}
	prev := -1
	for _, h := range on.Keyword.Hits {
		if !want[h.ID] {
			t.Fatalf("on: %s in the pool is not in the weighted top %d", h.ID, n)
		}
		pos := -1
		for i, x := range all.Keyword.Hits {
			if x.ID == h.ID {
				pos = i
			}
		}
		if pos <= prev {
			t.Fatal("on: the pool should keep the index's order")
		}
		prev = pos
	}
	notTool := func(res types.RecallResult) int {
		c := 0
		for _, f := range res.Facts {
			if f.Source != types.SourceTool {
				c++
			}
		}
		return c
	}
	if notTool(offRes) != 0 || notTool(onRes) == 0 {
		t.Fatalf("returned non-tool facts: off %d, on %d", notTool(offRes), notTool(onRes))
	}

	// Without a Downweight, or on the full-scan path, the setting does
	// nothing.
	for _, c := range []struct {
		x  RecallExperiment
		dw func(types.Fact) float64
	}{
		{RecallExperiment{CappedPath: true, NoRecency: true, CandidateLimit: n}, nil},
		{RecallExperiment{NoRecency: true}, demoteTool},
	} {
		get := func(x RecallExperiment) []types.FactID {
			res, err := m.Recall(q, 5, 0, RecallOptions{Downweight: c.dw, Experiment: &x})
			if err != nil {
				t.Fatal(err)
			}
			var out []types.FactID
			for _, f := range res.Facts {
				out = append(out, f.ID)
			}
			return out
		}
		x := c.x
		base := get(x)
		x.WeightedPool = true
		if got := get(x); fmt.Sprint(got) != fmt.Sprint(base) {
			t.Fatalf("%+v: WeightedPool changed the result without effect expected:\n%v\n%v", c.x, base, got)
		}
	}
}

// weightedPool reads deeper only as far as an unread hit could still
// enter, and reads to the end when a factor above 1 voids the bound.
func TestWeightedPoolStops(t *testing.T) {
	m := seedWeightedPool(t)
	ids, err := m.Store.AllIDs()
	if err != nil {
		t.Fatal(err)
	}
	list := make([]types.ScoredFact, len(ids))
	for i, id := range ids {
		list[i] = types.ScoredFact{FactID: id, Score: 1 / float64(i+1)}
	}
	var reads []int
	query := func(limit int) []types.ScoredFact {
		reads = append(reads, limit)
		return list[:min(limit, len(list))]
	}
	// No demotion: the first read already holds the top n.
	pool, depth, err := m.weightedPool(5, query, 1, func(types.Fact) float64 { return 1 })
	if err != nil || len(pool) != 5 || depth != 20 || len(reads) != 1 {
		t.Fatalf("neutral: pool %d depth %d reads %v err %v", len(pool), depth, reads, err)
	}
	for i := range pool {
		if pool[i] != list[i] {
			t.Fatalf("neutral: pool[%d] = %v, want %v", i, pool[i], list[i])
		}
	}
	reads = nil
	if _, depth, _ = m.weightedPool(5, query, 1, func(types.Fact) float64 { return 2 }); depth != len(list) {
		t.Fatalf("factor above 1: depth %d, want the whole list %d (reads %v)", depth, len(list), reads)
	}
}
