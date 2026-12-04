package qa

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// RoleRankEnv names the environment variable the replays read to set
// Experiment.RoleRank (ParseRoleRank gives its syntax). The qa package
// never reads it itself.
const RoleRankEnv = "SHMEM_EXP_ROLE_RANK"

// RoleRank applies a per-role weight to the ranking after fusion and the
// rerank, before the budget cut, instead of to first-stage keyword scores
// (where rank fusion with an embedding index reads only ranks, so a score
// weight that does not reorder the keyword list has no effect).
//
// Each of the top N facts scores Weight(role) / (1 + (rank-1)/Scale),
// where rank is its place in the incoming order; the top N are re-sorted
// by that score (stable) and the facts below N follow unchanged. A small
// Scale keeps the incoming order mostly intact; a large one lets the role
// weights move facts far. A fact's role is "user" when production's
// keyword index would give it the user boost and its source otherwise
// ("llm", "tool", ...); a role with no weight takes 1.
//
// ToolStores applies the weights only in a store that holds tool-output
// facts (an agent work log); elsewhere the order is unchanged.
type RoleRank struct {
	N          int                `json:"n"`
	Scale      float64            `json:"scale"`
	Weights    map[string]float64 `json:"weights"`
	ToolStores bool               `json:"tool_stores,omitempty"`
}

// ParseRoleRank reads "n:scale:role=w[,role=w...][,tool-stores]", for
// example "300:50:user=0.58,llm=0.67,tool-stores". An empty string is off
// (nil).
func ParseRoleRank(v string) (*RoleRank, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.SplitN(v, ":", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("role rank %q: want n:scale:role=w,...", v)
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n < 2 || n > 5000 {
		return nil, fmt.Errorf("role rank %q: n must be in [2, 5000]", v)
	}
	scale, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil || scale <= 0 || scale > 10000 {
		return nil, fmt.Errorf("role rank %q: scale must be in (0, 10000]", v)
	}
	r := &RoleRank{N: n, Scale: scale, Weights: map[string]float64{}}
	for _, term := range strings.Split(parts[2], ",") {
		term = strings.TrimSpace(term)
		switch {
		case term == "":
		case term == "tool-stores":
			r.ToolStores = true
		case strings.Contains(term, "="):
			k, val, _ := strings.Cut(term, "=")
			x, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			if err != nil || x <= 0 || x > 100 {
				return nil, fmt.Errorf("role rank %q: weight for %q must be in (0, 100]", v, k)
			}
			r.Weights[strings.TrimSpace(k)] = x
		default:
			return nil, fmt.Errorf("role rank %q: unknown term %q", v, term)
		}
	}
	if len(r.Weights) == 0 {
		return nil, fmt.Errorf("role rank %q: name at least one role weight", v)
	}
	return r, nil
}

func (e *Experiment) roleRank() *RoleRank {
	if e == nil || e.RoleRank == nil || e.RoleRank.N <= 0 {
		return nil
	}
	return e.RoleRank
}

// recallDepth is the recall depth under the setting: at least N.
func (r *RoleRank) recallDepth(depth int) int {
	if r == nil {
		return depth
	}
	return max(depth, r.N)
}

// roleOf is a fact's role as the keyword index's user boost reads it in
// production: "user" for a user-sourced fact or one tagged "[user]",
// unless the content is injected framing; its source otherwise.
func roleOf(f types.Fact) string {
	if !injected.IsInjected(f.Content) &&
		(f.Source == types.SourceUser || strings.Contains(strings.ToLower(f.Content), "[user]")) {
		return string(types.SourceUser)
	}
	return string(f.Source)
}

// roleRankToolStores caches whether a store holds tool facts, keyed by the
// store's file and newest row.
var roleRankToolStores sync.Map

func storeHasTool(fs *store.FactStore) bool {
	if fs == nil {
		return false
	}
	maxID, err := fs.MaxRowID()
	if err != nil {
		return false
	}
	key := fmt.Sprintf("%s\x00%d", fs.Path(), maxID)
	if v, ok := roleRankToolStores.Load(key); ok {
		return v.(bool)
	}
	has, err := fs.HasSource(types.SourceTool)
	if err != nil {
		return false
	}
	roleRankToolStores.Store(key, has)
	return has
}

// apply re-sorts the top N of facts by role-weighted rank and returns the
// new order (the facts below N follow unchanged).
func (r *RoleRank) apply(fs *store.FactStore, facts []types.Fact) []types.Fact {
	if r == nil || len(facts) < 2 {
		return facts
	}
	if r.ToolStores && !storeHasTool(fs) {
		return facts
	}
	n := min(r.N, len(facts))
	score := make([]float64, n)
	for i := 0; i < n; i++ {
		w, ok := r.Weights[roleOf(facts[i])]
		if !ok {
			w = 1
		}
		score[i] = w / (1 + float64(i)/r.Scale)
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return score[order[a]] > score[order[b]] })
	out := make([]types.Fact, 0, len(facts))
	for _, i := range order {
		out = append(out, facts[i])
	}
	return append(out, facts[n:]...)
}
