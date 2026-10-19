package db

import (
	"math/rand"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// sortRanked must impose a TOTAL order, not just a score order. rankedList is
// built by ranging over a map, so its input order is randomized per process,
// and full-scan parks every unmatched fact at an identical floor score — so
// without a tie-break, two runs over the same store disagree about which facts
// sit at the budget boundary. That makes a benchmark unreproducible and lets a
// recorded trace describe facts the answer never saw.
func TestSortRankedIsTotalOrder(t *testing.T) {
	// Deliberately tie-heavy: four facts share the floor score.
	base := []ranked{
		{factID: types.FactID("f-delta"), score: 0.1},
		{factID: types.FactID("f-alpha"), score: 0.9},
		{factID: types.FactID("f-charlie"), score: 0.1},
		{factID: types.FactID("f-bravo"), score: 0.1},
		{factID: types.FactID("f-echo"), score: 0.1},
		{factID: types.FactID("f-foxtrot"), score: 0.5},
	}

	want := []types.FactID{
		"f-alpha",   // 0.9
		"f-foxtrot", // 0.5
		"f-bravo",   // 0.1, then ascending by id
		"f-charlie",
		"f-delta",
		"f-echo",
	}

	// Any input permutation must produce the same output.
	rng := rand.New(rand.NewSource(1))
	for attempt := 0; attempt < 50; attempt++ {
		list := make([]ranked, len(base))
		copy(list, base)
		rng.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })

		sortRanked(list)

		for i, w := range want {
			if list[i].factID != w {
				got := make([]types.FactID, len(list))
				for j, r := range list {
					got[j] = r.factID
				}
				t.Fatalf("attempt %d: position %d = %q, want %q\n got: %v\nwant: %v",
					attempt, i, list[i].factID, w, got, want)
			}
		}
	}
}

// Scores must still dominate: a tie-break that outranked a better score would
// silently degrade retrieval while looking deterministic.
func TestSortRankedPrefersScoreOverID(t *testing.T) {
	list := []ranked{
		{factID: types.FactID("zzz"), score: 1.0},
		{factID: types.FactID("aaa"), score: 0.2},
	}
	sortRanked(list)
	if list[0].factID != "zzz" {
		t.Fatalf("score must outrank the id tie-break: got %q first", list[0].factID)
	}
}
