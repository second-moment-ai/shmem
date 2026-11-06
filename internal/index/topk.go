package index

import (
	"container/heap"
	"sort"

	"github.com/second-moment-ai/shmem/internal/types"
)

// topK keeps the highest-scoring facts offered to it: all of them when
// limit <= 0, otherwise the best limit, in a min-heap so each offer is
// O(log limit) and memory stays at limit regardless of how many are offered.
type topK struct {
	limit int
	h     scoredHeap
}

func newTopK(limit int) *topK { return &topK{limit: limit} }

func (t *topK) offer(f types.ScoredFact) {
	if t.limit <= 0 || len(t.h) < t.limit {
		heap.Push(&t.h, f)
		return
	}
	if f.Score > t.h[0].Score {
		t.h[0] = f
		heap.Fix(&t.h, 0)
	}
}

// sorted returns the kept facts, best first.
func (t *topK) sorted() []types.ScoredFact {
	out := []types.ScoredFact(t.h)
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// scoredHeap is a min-heap on Score.
type scoredHeap []types.ScoredFact

func (h scoredHeap) Len() int           { return len(h) }
func (h scoredHeap) Less(i, j int) bool { return h[i].Score < h[j].Score }
func (h scoredHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *scoredHeap) Push(x any)        { *h = append(*h, x.(types.ScoredFact)) }
func (h *scoredHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
