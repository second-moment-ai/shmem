package index

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestTopK_MatchesFullSort(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var all []types.ScoredFact
	for i := range 1000 {
		all = append(all, types.ScoredFact{FactID: types.FactID(fmt.Sprint(i)), Score: rng.Float64()})
	}
	want := append([]types.ScoredFact(nil), all...)
	sort.Slice(want, func(i, j int) bool { return want[i].Score > want[j].Score })

	for _, limit := range []int{0, 1, 7, 1000, 5000} {
		top := newTopK(limit)
		for _, f := range all {
			top.offer(f)
		}
		got := top.sorted()
		n := len(want)
		if limit > 0 && limit < n {
			n = limit
		}
		if len(got) != n {
			t.Fatalf("limit %d: got %d, want %d", limit, len(got), n)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("limit %d: position %d is %+v, want %+v", limit, i, got[i], want[i])
			}
		}
	}
}
