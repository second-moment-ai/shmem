package db

import (
	"reflect"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSplitGroupHelpers(t *testing.T) {
	parent := func(id types.FactID) types.FactID {
		if len(id) > 1 {
			return id[:1]
		}
		return id
	}
	sf := func(ids ...types.FactID) []types.ScoredFact {
		out := make([]types.ScoredFact, len(ids))
		for i, id := range ids {
			out[i] = types.ScoredFact{FactID: id}
		}
		return out
	}
	cut, more := groupCut(sf("a1", "b", "a2", "c", "d"), 2, parent)
	if !more || len(cut) != 3 {
		t.Fatalf("groupCut = %v, %v; want 3 entries, more", cut, more)
	}
	if got := parentRanks([]types.FactID{"a1", "b", "a2", "c"}, parent); !reflect.DeepEqual(got, []int{1, 2, 3, 3}) {
		t.Fatalf("parentRanks = %v", got)
	}
	list := []ranked{{"a1", 4}, {"b", 3}, {"c", 2}, {"a2", 1}}
	got := groupSelect(list, 2, parent)
	if len(got) != 3 || got[2].factID != "a2" {
		t.Fatalf("groupSelect = %v", got)
	}
	calls := 0
	q := func(limit int) []types.ScoredFact {
		calls++
		all := sf("a1", "a2", "a3", "a4", "b", "c")
		return all[:min(limit, len(all))]
	}
	if got := groupedQuery(q, 2, parent); len(got) != 5 || calls < 2 {
		t.Fatalf("groupedQuery = %v after %d calls", got, calls)
	}
}

func TestScalePool(t *testing.T) {
	x := &RecallExperiment{PoolScale: 1.35}
	if got := x.scalePool(480, false); got != 648 {
		t.Fatalf("scalePool = %d", got)
	}
	if got := x.scalePool(480, true); got != 480 {
		t.Fatalf("full scan scalePool = %d", got)
	}
	if got := (*RecallExperiment)(nil).scalePool(480, false); got != 480 {
		t.Fatalf("nil scalePool = %d", got)
	}
}
