package db

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// RolePrior replaces the keyword index's fixed user boost with one
// multiplicative weight per fact role (RecallExperiment.RolePrior).
//
// A fact's role is "user" when production would give it the user boost
// (userBoosted, so the "[user]" content tag still counts) and its source
// otherwise ("llm", "tool", ...). Each keyword hit's score is multiplied by
// its role's weight; a role with no weight takes 1.
//
// The weights are either given (Weights) or derived from the store with no
// labels (InverseShare > 0): weight = (n_max / n_role)^InverseShare, where
// n_role is the role's fact count by source and n_max the largest role's,
// so the most common role keeps 1 and rarer roles rise. When both are set,
// Weights override the derived value for the roles they name.
//
// ToolStores applies the weights only to a store that holds tool-output
// facts (an agent work log); a store without them (a chat log) keeps the
// production user boost.
//
// ToolSessions applies the weights per session instead: only to facts whose
// session (metadata session_id) holds at least one tool-output fact, an
// agent-work session. Facts in sessions without tool calls (chat or
// brainstorming) and facts with no session_id keep the production user
// boost, in every store.
type RolePrior struct {
	Weights      map[string]float64 `json:"weights,omitempty"`
	InverseShare float64            `json:"inverse_share,omitempty"`
	ToolStores   bool               `json:"tool_stores,omitempty"`
	ToolSessions bool               `json:"tool_sessions,omitempty"`
}

// ParseRolePrior reads a role-prior setting:
//
//	"equal"                 every role 1 (the user boost removed)
//	"inverse-share[:p]"     weight (n_max/n_role)^p, p defaults to 1
//	"user=1.2,llm=1.6,..."  explicit weights; unnamed roles take 1
//	"tool-stores"           (with any of the above) only in stores
//	                        holding tool facts
//	"tool-sessions"         (with any of the above) only to facts in
//	                        sessions holding tool facts
//
// An explicit list may follow an inverse-share term after a comma. An
// empty string is off (nil).
func ParseRolePrior(v string) (*RolePrior, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	p := &RolePrior{Weights: map[string]float64{}}
	for _, term := range strings.Split(v, ",") {
		term = strings.TrimSpace(term)
		switch {
		case term == "equal":
		case term == "tool-stores":
			p.ToolStores = true
		case term == "tool-sessions":
			p.ToolSessions = true
		case term == "inverse-share" || strings.HasPrefix(term, "inverse-share:"):
			p.InverseShare = 1
			if i := strings.IndexByte(term, ':'); i >= 0 {
				x, err := strconv.ParseFloat(term[i+1:], 64)
				if err != nil || x <= 0 {
					return nil, fmt.Errorf("role prior %q: inverse-share exponent must be > 0", v)
				}
				p.InverseShare = x
			}
		case strings.Contains(term, "="):
			k, val, _ := strings.Cut(term, "=")
			x, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			if err != nil || x <= 0 {
				return nil, fmt.Errorf("role prior %q: weight for %q must be > 0", v, k)
			}
			p.Weights[strings.TrimSpace(k)] = x
		default:
			return nil, fmt.Errorf("role prior %q: unknown term %q", v, term)
		}
	}
	return p, nil
}

// String is the setting in ParseRolePrior's syntax, roles sorted.
func (p *RolePrior) String() string {
	if p == nil {
		return ""
	}
	var parts []string
	gates := 0
	if p.ToolStores {
		parts = append(parts, "tool-stores")
		gates++
	}
	if p.ToolSessions {
		parts = append(parts, "tool-sessions")
		gates++
	}
	if p.InverseShare > 0 {
		parts = append(parts, "inverse-share:"+strconv.FormatFloat(p.InverseShare, 'g', -1, 64))
	}
	keys := make([]string, 0, len(p.Weights))
	for k := range p.Weights {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.FormatFloat(p.Weights[k], 'g', -1, 64))
	}
	if len(parts) == gates {
		parts = append(parts, "equal")
	}
	return strings.Join(parts, ",")
}

// factRole is a fact's role under the keyword index's provenance mode.
func factRole(source types.Source, content, provenance string) string {
	if userBoosted(source, content, provenance) {
		return string(types.SourceUser)
	}
	return string(source)
}

// roleCounts caches a store's fact counts by source, keyed by the store
// and its size, so a replay pays for the count once.
var roleCounts struct {
	mu sync.Mutex
	m  map[*store.FactStore]roleCountEntry
}

type roleCountEntry struct {
	n      int
	counts map[types.Source]int
}

func storeRoleCounts(s *store.FactStore) (map[types.Source]int, error) {
	n, err := s.Len()
	if err != nil {
		return nil, err
	}
	roleCounts.mu.Lock()
	defer roleCounts.mu.Unlock()
	if e, ok := roleCounts.m[s]; ok && e.n == n {
		return e.counts, nil
	}
	counts, err := s.Stats("")
	if err != nil {
		return nil, err
	}
	if roleCounts.m == nil {
		roleCounts.m = map[*store.FactStore]roleCountEntry{}
	}
	roleCounts.m[s] = roleCountEntry{n: n, counts: counts}
	return counts, nil
}

// resolve returns the weight per role for store s, nil when the prior
// does not apply to s (ToolStores and s holds no tool facts).
func (p *RolePrior) resolve(s *store.FactStore) map[string]float64 {
	if p.ToolStores && s != nil {
		if has, err := s.HasSource(types.SourceTool); err != nil || !has {
			return nil
		}
	}
	w := map[string]float64{}
	if p.InverseShare > 0 && s != nil {
		if counts, err := storeRoleCounts(s); err == nil {
			max := 0
			for _, n := range counts {
				if n > max {
					max = n
				}
			}
			for src, n := range counts {
				if n > 0 {
					w[string(src)] = math.Pow(float64(max)/float64(n), p.InverseShare)
				}
			}
		}
	}
	for k, x := range p.Weights {
		w[k] = x
	}
	return w
}

// roleWeight is the weight of role in w, 1 when unnamed.
func roleWeight(w map[string]float64, role string) float64 {
	if x, ok := w[role]; ok {
		return x
	}
	return 1
}

// toolSessionFacts caches a store's facts in tool-holding sessions, keyed
// by the store and its size, so a replay pays for the pass once per store
// state.
var toolSessionFacts struct {
	mu sync.Mutex
	m  map[*store.FactStore]toolSessionEntry
}

type toolSessionEntry struct {
	n   int
	ids map[types.FactID]bool
}

// scope returns the facts the weights apply to in store s under
// ToolSessions (nil when the prior is not per session: every fact). An
// error leaves the weights applying to no fact, so the store scores as in
// production.
func (p *RolePrior) scope(s *store.FactStore) map[types.FactID]bool {
	if !p.ToolSessions || s == nil {
		return nil
	}
	n, err := s.Len()
	if err != nil {
		return map[types.FactID]bool{}
	}
	toolSessionFacts.mu.Lock()
	defer toolSessionFacts.mu.Unlock()
	if e, ok := toolSessionFacts.m[s]; ok && e.n == n {
		return e.ids
	}
	ids, err := s.FactIDsInSessionsWithSource(types.SourceTool)
	if err != nil {
		return map[types.FactID]bool{}
	}
	if toolSessionFacts.m == nil {
		toolSessionFacts.m = map[*store.FactStore]toolSessionEntry{}
	}
	toolSessionFacts.m[s] = toolSessionEntry{n: n, ids: ids}
	return ids
}
