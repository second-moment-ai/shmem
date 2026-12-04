package qa

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// SplitPoolEnv and SplitGroupEnv name the environment variables the
// replays read to turn on Experiment.SplitPool and Experiment.SplitGroup
// (ParseSplitPool and ParseSplitGroup give their syntax). The qa package
// never reads them itself.
const (
	SplitPoolEnv  = "SHMEM_EXP_SPLIT_POOL"
	SplitGroupEnv = "SHMEM_EXP_SPLIT_GROUP"
)

// ParseSplitPool reads the candidate-pool scale for a split store, a
// number above 1 (for example "1.35"). An empty string is off (0).
func ParseSplitPool(v string) (float64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 1 || f > 10 {
		return 0, fmt.Errorf("split pool %q: want a scale in [1, 10]", v)
	}
	return f, nil
}

// SplitGroup makes the pieces of a fact split at save time
// (db.SplitFacts) compete as one candidate: recall counts them once
// against its candidate limits and its cut (db.RecallExperiment.
// SplitGroup), and the fact-count budget counts them once. For each fact
// kept, the reader gets its best-ranked pieces, in piece order, up to
// Chars characters in all (the first piece always).
type SplitGroup struct {
	// Chars is the most characters one split fact's pieces may send
	// together (> 0).
	Chars int `json:"chars"`
	// Relevant, when set, chooses each kept fact's pieces among all of
	// them by their match to the question (pickRelevant) rather than by
	// rank (ParseSplitRel). false is SHMEM_EXP_SPLIT_GROUP's behaviour.
	Relevant bool `json:"relevant,omitempty"`
	// RankWeight is how much a piece's retrieval rank adds to its
	// relevance score under Relevant (see pickRelevant).
	RankWeight float64 `json:"rank_weight,omitempty"`
}

// ParseSplitGroup reads "chars", for example "4000". An empty string is
// off (nil).
func ParseSplitGroup(v string) (*SplitGroup, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("split group %q: chars must be a positive integer", v)
	}
	return &SplitGroup{Chars: n}, nil
}

// splitGroup returns the experiment's setting, nil when off.
func (e *Experiment) splitGroup() *SplitGroup {
	if e == nil || e.SplitGroup == nil || e.SplitGroup.Chars <= 0 {
		return nil
	}
	return e.SplitGroup
}

// splitParent returns the id of the fact f was split from, or f's own id.
func splitParent(f types.Fact) types.FactID {
	if p := f.Metadata[db.SplitParentKey]; p != "" {
		return types.FactID(p)
	}
	return f.ID
}

func splitPiece(f types.Fact) int {
	n, _ := strconv.Atoi(f.Metadata[db.SplitPieceKey])
	return n
}

// pick keeps, for each split fact in ranked, its best-ranked pieces up to
// Chars characters, placed together at its best piece's position in
// piece order. Other facts are unchanged.
func (sg *SplitGroup) pick(ranked []types.Fact) []types.Fact {
	if sg == nil {
		return ranked
	}
	type unit struct {
		facts []types.Fact
		chars int
	}
	var order []types.FactID
	units := map[types.FactID]*unit{}
	for _, f := range ranked {
		p := splitParent(f)
		u, ok := units[p]
		if !ok {
			u = &unit{}
			units[p] = u
			order = append(order, p)
		}
		if len(u.facts) > 0 && (p == f.ID || u.chars+len(f.Content) > sg.Chars) {
			continue
		}
		u.facts = append(u.facts, f)
		u.chars += len(f.Content)
	}
	out := make([]types.Fact, 0, len(ranked))
	for _, p := range order {
		fs := units[p].facts
		sort.SliceStable(fs, func(i, j int) bool { return splitPiece(fs[i]) < splitPiece(fs[j]) })
		out = append(out, fs...)
	}
	return out
}

// entries returns how many leading facts of list cover its first n
// distinct split parents: n itself when sg is off.
func (sg *SplitGroup) entries(list []types.Fact, n int) int {
	if sg == nil {
		return n
	}
	return splitEntries(list, n)
}

// splitEntries returns how many leading facts of list cover its first n
// distinct split parents.
func splitEntries(list []types.Fact, n int) int {
	if n <= 0 {
		return n
	}
	seen := make(map[types.FactID]bool, n)
	for i, f := range list {
		p := splitParent(f)
		if !seen[p] {
			if len(seen) == n {
				return i
			}
			seen[p] = true
		}
	}
	return len(list)
}

// parentRanks returns, for each position of facts, one plus the number of
// distinct split parents ranked above it.
func parentRanks(facts []types.Fact) []int {
	ranks := make([]int, len(facts))
	seen := map[types.FactID]bool{}
	for i, f := range facts {
		ranks[i] = len(seen) + 1
		seen[splitParent(f)] = true
	}
	return ranks
}
