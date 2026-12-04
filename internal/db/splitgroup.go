package db

import (
	"sync"

	"github.com/second-moment-ai/shmem/internal/types"
)

// splitParentCache memoizes the piece -> parent map of a split store for
// RecallExperiment.SplitGroup, rebuilt when the store's size changes.
type splitParentCache struct {
	mu       sync.Mutex
	n        int
	parents  map[types.FactID]types.FactID
	children map[types.FactID][]types.FactID
}

// splitParentOf returns a function mapping a fact id to the id of the fact
// it was split from, or to itself when it is not a piece.
func (db *MemoryDB) splitParentOf() func(types.FactID) types.FactID {
	c := &db.splitParents
	c.mu.Lock()
	defer c.mu.Unlock()
	n, err := db.Store.Len()
	if err == nil && (c.parents == nil || n != c.n) {
		if m, err := db.Store.MetadataParents(SplitParentKey); err == nil {
			c.parents, c.n = m, n
			c.children = make(map[types.FactID][]types.FactID, len(m)/2)
			for piece, parent := range m {
				c.children[parent] = append(c.children[parent], piece)
			}
		}
	}
	m := c.parents
	return func(id types.FactID) types.FactID {
		if p, ok := m[id]; ok {
			return p
		}
		return id
	}
}

// SplitPieces returns the ids of every piece split from parent (in no
// particular order), or nil when parent is not a split fact.
func (db *MemoryDB) SplitPieces(parent types.FactID) []types.FactID {
	db.splitParentOf() // refreshes the cache when the store changed
	c := &db.splitParents
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]types.FactID(nil), c.children[parent]...)
}

// groupCut keeps the entries of list, in order, until n distinct parents
// are in; later entries are dropped, siblings of kept parents included.
// It also reports whether list held more than n distinct parents.
func groupCut(list []types.ScoredFact, n int, parent func(types.FactID) types.FactID) ([]types.ScoredFact, bool) {
	seen := make(map[types.FactID]bool, n)
	for i, sf := range list {
		p := parent(sf.FactID)
		if !seen[p] {
			if len(seen) == n {
				return list[:i], true
			}
			seen[p] = true
		}
	}
	return list, false
}

// groupedQuery asks query for enough entries that its pool holds n
// distinct parents (doubling the limit up to 16n), and cuts it there.
func groupedQuery(query func(limit int) []types.ScoredFact, n int, parent func(types.FactID) types.FactID) []types.ScoredFact {
	if n <= 0 {
		return query(n)
	}
	for limit := 2 * n; ; limit *= 2 {
		list := query(limit)
		cut, more := groupCut(list, n, parent)
		if more || len(list) < limit || limit >= 16*n {
			return cut
		}
	}
}

// parentRanks returns, for each position of order, the rank fusion uses
// under SplitGroup: one plus the number of distinct parents ranked above
// it, so a fact's siblings never push other facts down.
func parentRanks(order []types.FactID, parent func(types.FactID) types.FactID) []int {
	ranks := make([]int, len(order))
	seen := map[types.FactID]bool{}
	for i, id := range order {
		ranks[i] = len(seen) + 1
		seen[parent(id)] = true
	}
	return ranks
}

// groupSelect returns the entries of list that belong to its first n
// distinct parents, in rank order.
func groupSelect(list []ranked, n int, parent func(types.FactID) types.FactID) []ranked {
	keep := make(map[types.FactID]bool, n)
	for _, r := range list {
		if len(keep) == n {
			break
		}
		keep[parent(r.factID)] = true
	}
	out := make([]ranked, 0, len(keep))
	for _, r := range list {
		if keep[parent(r.factID)] {
			out = append(out, r)
		}
	}
	return out
}
