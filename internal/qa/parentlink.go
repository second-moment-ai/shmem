package qa

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ParentLinkEnv names the environment variable the replays read to turn on
// Experiment.ParentLink (ParseParentLink gives its syntax). The qa package
// never reads it itself.
const ParentLinkEnv = "SHMEM_EXP_PARENT_LINK"

// ParentLink promotes facts linked by capture metadata to the top-ranked
// facts into the budget, in place of the lowest-ranked ones
// (admitParentLinked). The budget does not grow.
//
// A fact is linked to an anchor when both carry a turn_id (capture
// metadata) and either the turn metadata joins them directly (the same
// turn, one turn the other's parent, or the same tool call), or they share
// a session_id and lie within Span places of each other in the store's time
// order. A linked fact is admitted only if it also matches the question:
// it must be in the recall's own ranking, within Extra places below the
// budget cut. Facts without capture metadata are never anchors or
// admitted.
type ParentLink struct {
	// Anchors is how many of the top facts anchor links; it also caps how
	// many facts one question admits.
	Anchors int `json:"anchors"`
	// Span is how many places on each side of an anchor, in store time
	// order, a same-session fact may sit.
	Span int `json:"span"`
	// ExtraPct is the depth below the budget cut that may compete, as a
	// percentage of the budget (33 with a budget of 120 lets ranks 121 to
	// 159 compete).
	ExtraPct int `json:"extra_pct"`
}

// ParseParentLink reads "anchors:span:extra_pct" (for example "10:3:33").
// An empty string is off (nil).
func ParseParentLink(v string) (*ParentLink, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) != 3 {
		return nil, fmt.Errorf("parent link %q: want anchors:span:extra_pct", v)
	}
	var n [3]int
	for i, p := range parts {
		x, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || x <= 0 {
			return nil, fmt.Errorf("parent link %q: each value must be a positive integer", v)
		}
		n[i] = x
	}
	return &ParentLink{Anchors: n[0], Span: n[1], ExtraPct: n[2]}, nil
}

// parentLink returns the experiment's setting, nil when off.
func (e *Experiment) parentLink() *ParentLink {
	if e == nil || e.ParentLink == nil || e.ParentLink.Anchors <= 0 {
		return nil
	}
	return e.ParentLink
}

// recallDepth is how many facts a recall returns under the setting: the
// budget plus the competing depth below it.
func (pl *ParentLink) recallDepth(budget int) int {
	if pl == nil || budget <= 0 {
		return budget
	}
	return budget + budget*pl.ExtraPct/100
}

// linkMeta is the capture metadata a link is read from.
type linkMeta struct{ turn, parent, tool, session string }

func linkMetaOf(f types.Fact) (linkMeta, bool) {
	m := linkMeta{turn: f.Metadata["turn_id"], parent: f.Metadata["parent_turn_id"],
		tool: f.Metadata["tool_use_id"], session: f.Metadata["session_id"]}
	return m, m.turn != ""
}

// directLink reports whether the turn metadata joins a and c.
func directLink(a, c linkMeta) bool {
	return a.turn == c.turn || (a.parent != "" && c.turn == a.parent) ||
		(c.parent != "" && c.parent == a.turn) || (a.tool != "" && a.tool == c.tool)
}

// admitParentLinked returns the first budget facts of ranked with the facts
// linked to the anchors (see ParentLink) promoted from below the cut. Each
// admitted fact is placed right behind its anchor; the list is cut back to
// the budget, so the lowest-ranked facts make way. ranked is the recall's
// order after the caller's filter; facts past the budget are the
// competitors, in rank order. Returns the list and the admitted ids.
func admitParentLinked(s *store.FactStore, ranked []types.Fact, budget int, pl *ParentLink) ([]types.Fact, []types.FactID) {
	if pl == nil || budget <= 0 || len(ranked) <= budget {
		if len(ranked) > budget && budget > 0 {
			ranked = ranked[:budget]
		}
		return ranked, nil
	}
	base, pool := ranked[:budget], ranked[budget:]
	type anchor struct {
		meta linkMeta
		near map[types.FactID]bool
	}
	var anchors []anchor
	idx := map[int]int{} // anchor slot -> position in base
	for i := 0; i < len(base) && i < pl.Anchors; i++ {
		m, ok := linkMetaOf(base[i])
		if !ok {
			continue
		}
		a := anchor{meta: m}
		if m.session != "" && s != nil {
			if ids, err := s.Neighbors(base[i].ID, pl.Span); err == nil {
				a.near = make(map[types.FactID]bool, len(ids))
				for _, id := range ids {
					a.near[id] = true
				}
			}
		}
		idx[len(anchors)] = i
		anchors = append(anchors, a)
	}
	if len(anchors) == 0 {
		return base, nil
	}
	behind := map[int][]types.Fact{} // base position -> admitted facts
	var admitted []types.FactID
	for _, c := range pool {
		if len(admitted) >= pl.Anchors {
			break
		}
		cm, ok := linkMetaOf(c)
		if !ok {
			continue
		}
		for k, a := range anchors {
			if directLink(a.meta, cm) || (cm.session != "" && cm.session == a.meta.session && a.near[c.ID]) {
				behind[idx[k]] = append(behind[idx[k]], c)
				admitted = append(admitted, c.ID)
				break
			}
		}
	}
	if len(admitted) == 0 {
		return base, nil
	}
	out := make([]types.Fact, 0, budget+len(admitted))
	for i, f := range base {
		out = append(out, f)
		out = append(out, behind[i]...)
	}
	out = out[:budget]
	// An admitted fact behind a low anchor can fall past the cut on a
	// small budget; report only those that stayed.
	inBase := make(map[types.FactID]bool, len(base))
	for _, f := range base {
		inBase[f.ID] = true
	}
	admitted = admitted[:0]
	for _, f := range out {
		if !inBase[f.ID] {
			admitted = append(admitted, f.ID)
		}
	}
	return out, admitted
}

// RolePriorEnv names the environment variable the replays read to turn on
// Experiment.RolePrior (db.ParseRolePrior gives its syntax). The qa package
// never reads it itself.
const RolePriorEnv = "SHMEM_EXP_ROLE_PRIOR"
