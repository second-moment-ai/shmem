package qa

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/rankterms"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// IdentLinks lets score flow from the top-ranked facts to the facts that
// share a rare identifier with them (a path, a commit hash, a pull request
// number, a snake_case or camelCase name) before the budget cut, so facts
// that answer a question together, such as a change and the review that
// names the same file, can enter the budget even when each matches the
// question weakly on its own. The budget does not grow: facts lifted
// above the cut push the lowest-scored ones out. Identifier links are off
// by default (SHMEM_QA_IDENT_LINKS=on turns them on); the stage still
// runs for the session and parent links below, with NoIdents set.
//
// Scores are rank based: the fact at place r (from 0) scores 1/(60+r),
// the reciprocal-rank form recall's fusion uses. Each of the top Seeds
// facts passes Alpha times its score to every fact that shares one of its
// identifiers (rankterms.Identifiers) found in at least 2 and at most
// MaxDF facts of the store (the store's fact_idents index; MaxDF is at
// most store.IdentRowCap), once per
// seed. A fact's new score is its own plus what it receives, and the list
// is sorted again. A linked fact may come from outside the ranking; it
// then has no score of its own and must pass the caller's filter. At most
// Cap facts from below the cut (or outside the ranking) enter the budget.
//
// When Span is above 0, each seed also links to the facts of its own
// session within Span places of it in the session's capture order
// (store.SessionNeighbors), on the same terms: the same share of the
// seed's score, once per seed whichever way a fact is linked, under the
// same Cap. A seed with no session has no session links.
//
// A share that comes by a session or parent link (below) is scaled by
// the question's read-time downweight (see buildDownweight), the
// multiplier recall applies to a fact's own score, so a tool capture or
// harness boilerplate next to a seed in its session gets the demotion it
// would have had in recall. A share that comes by an identifier link is
// not scaled, and a fact a seed links both by identifier and by session
// or parent gets that seed's share once, unscaled: a shared rare
// identifier is evidence of its own, and with session and parent links
// off the result is what the identifier links alone always gave.
//
// When Parents is set, each seed also links, on the same terms, to its
// parent in its session's message tree and to up to parentLinkChildren of
// its children (store.MessageRelatives): the prompt a reply answers, the
// tool call a result came from, the reply that follows. A seed with no
// message-tree node has no parent links.
type IdentLinks struct {
	Seeds int     `json:"seeds"`
	MaxDF int     `json:"max_df"`
	Alpha float64 `json:"alpha"`
	Cap   int     `json:"cap"`
	// Span is how many places on each side of a seed, in its session's
	// capture order, a fact may sit and be linked; 0 turns session links
	// off. Set by SHMEM_QA_SESSION_LINKS (ParseSessionSpan).
	Span int `json:"span,omitempty"`
	// Parents turns parent links on. Set by SHMEM_QA_PARENT_LINKS.
	Parents bool `json:"parents,omitempty"`
	// NoIdents turns the identifier links off and keeps the session and
	// parent links: SHMEM_QA_IDENT_LINKS=off with either of those on.
	NoIdents bool `json:"no_idents,omitempty"`
}

// parentLinkChildren is how many of a seed's children in the message
// tree parent links reach, the earliest first. A message usually has
// one child (the next message of its turn); a tool call's results and a
// prompt's replies can have a few.
const parentLinkChildren = 3

// linkRankK is the reciprocal-rank constant the link scores use.
const linkRankK = 60.0

// ParseIdentLinks reads "seeds:max_df:alpha:cap", for example
// "20:20:0.25:20", or "on" for that default. An empty string or "off"
// leaves identifier links off (nil), the default.
func ParseIdentLinks(v string) (*IdentLinks, error) {
	v = strings.TrimSpace(v)
	if v == "" || strings.EqualFold(v, settingOff) {
		return nil, nil
	}
	if strings.EqualFold(v, "on") {
		d := defaultIdentLinks
		return &d, nil
	}
	f, err := parseFields(v, 4)
	if err != nil {
		return nil, fmt.Errorf("ident links %q: %v (seeds:max_df:alpha:cap)", v, err)
	}
	for _, i := range []int{0, 1, 3} {
		if f[i] != math.Trunc(f[i]) || f[i] < 1 || f[i] > 10000 {
			return nil, fmt.Errorf("ident links %q: seeds, max_df and cap must be integers in [1, 10000]", v)
		}
	}
	if f[1] < 2 || f[1] > store.IdentRowCap {
		return nil, fmt.Errorf("ident links %q: max_df must be in [2, %d]", v, store.IdentRowCap)
	}
	if f[2] <= 0 {
		return nil, fmt.Errorf("ident links %q: alpha must be positive", v)
	}
	return &IdentLinks{Seeds: int(f[0]), MaxDF: int(f[1]), Alpha: f[2], Cap: int(f[3])}, nil
}

// String gives the setting in ParseIdentLinks' syntax, "off" for nil.
func (l *IdentLinks) String() string {
	if l != nil && l.NoIdents {
		return settingOff
	}
	if l == nil {
		return settingOff
	}
	return fmt.Sprintf("%d:%d:%g:%d", l.Seeds, l.MaxDF, l.Alpha, l.Cap)
}

// maxSessionSpan bounds the session span, so the session lookups per ask
// stay a small fixed amount of work.
const maxSessionSpan = 100

// ParseSessionSpan reads the session-link span: a number of places in
// [1, 100], "on" (defaultSessionSpan), or "off" or "0" (0, off). An empty
// string is defaultSessionSpan, the default.
func ParseSessionSpan(v string) (int, error) {
	v = strings.TrimSpace(v)
	switch {
	case strings.EqualFold(v, settingOff):
		return 0, nil
	case v == "", strings.EqualFold(v, "on"):
		return defaultSessionSpan, nil
	}
	n, err := strconv.Atoi(v)
	if err == nil && n == 0 {
		return 0, nil
	}
	if err != nil || n < 1 || n > maxSessionSpan {
		return 0, fmt.Errorf("session links %q: want a span in [1, %d], on, or off (0)", v, maxSessionSpan)
	}
	return n, nil
}

// linkPoolPct is how far below the budget, in percent of it, the ranking
// is kept for links to lift facts from. The study's ranking held a third
// more facts than the budget at this step.
const linkPoolPct = 133

// pool is the ranking depth the links need for a budget.
func (l *IdentLinks) pool(budget int) int {
	if l == nil || budget <= 0 {
		return budget
	}
	return budget * linkPoolPct / 100
}

// identStore is what links read from the store; *store.FactStore
// provides it.
type identStore interface {
	IdentFacts(ident string, limit int) (ids []types.FactID, common bool, err error)
	SessionNeighbors(ids []types.FactID, span int) (map[types.FactID][]types.FactID, error)
	MessageRelatives(ids []types.FactID, maxChildren int) (map[types.FactID][]types.FactID, error)
	GetMany(ids []types.FactID) ([]types.Fact, error)
}

// propagate returns ranked re-ordered after the seeds pass score to the
// facts that share a rare identifier with them, (Span above 0) to their
// session neighbours and (Parents) to their parent and children, cut to
// budget, and the facts that entered the budget from below the cut or
// from outside the ranking. keep is the caller's filter for facts from
// outside it; weight, when not nil, scales what each fact receives by a
// session or parent link (the question's downweight), never what it
// receives by an identifier link. A lookup that fails links nothing.
// With Span 0 and Parents unset neither lookup is run, weight is not
// used, and the result is what the identifier links alone give.
func (l *IdentLinks) propagate(s identStore, ranked []types.Fact, unmatched map[types.FactID]bool, budget int, keep func(types.Fact) bool, weight func(types.Fact) float64) ([]types.Fact, []types.FactID) {
	if l == nil || s == nil || len(ranked) == 0 || budget <= 0 {
		return cutTo(ranked, budget), nil
	}
	type cand struct {
		fact types.Fact
		have bool // fact loaded
		rank int  // -1 when outside the ranking
		base float64
		// got is what identifier links pass, near what session and
		// parent links pass; only near is scaled by weight.
		got  float64
		near float64
	}
	byID := make(map[types.FactID]*cand, len(ranked))
	order := make([]*cand, 0, len(ranked))
	for i, f := range ranked {
		c := &cand{fact: f, have: true, rank: i, base: 1 / (linkRankK + float64(i))}
		byID[f.ID] = c
		order = append(order, c)
	}
	nSeeds := min(l.Seeds, len(ranked))
	// Full-scan padding matched nothing in the question: its identifiers
	// and its session say nothing about what the question is after.
	seeds := make([]types.FactID, 0, nSeeds)
	for _, f := range ranked[:nSeeds] {
		if !unmatched[f.ID] {
			seeds = append(seeds, f.ID)
		}
	}
	var near map[types.FactID][]types.FactID
	if l.Span > 0 && len(seeds) > 0 {
		near, _ = s.SessionNeighbors(seeds, l.Span)
	}
	var kin map[types.FactID][]types.FactID
	if l.Parents && len(seeds) > 0 {
		kin, _ = s.MessageRelatives(seeds, parentLinkChildren)
	}
	// link credits id with give once per seed (linked), to got for an
	// identifier link and to near for a session or parent link.
	link := func(id types.FactID, give float64, linked map[types.FactID]bool, byIdent bool) {
		if linked[id] {
			return
		}
		linked[id] = true
		c, ok := byID[id]
		if !ok {
			c = &cand{rank: -1}
			byID[id] = c
			order = append(order, c)
		}
		if byIdent {
			c.got += give
		} else {
			c.near += give
		}
	}
	hitsFor := map[string][]types.FactID{}
	for i := 0; i < nSeeds; i++ {
		seed := ranked[i]
		if unmatched[seed.ID] {
			continue
		}
		give := l.Alpha / (linkRankK + float64(i))
		linked := map[types.FactID]bool{seed.ID: true}
		// Identifier links first, so a fact this seed links both ways
		// takes the unscaled identifier share.
		for _, ident := range seedIdents(l, seed) {
			hits, ok := hitsFor[ident]
			if !ok {
				// One more than MaxDF tells a rare identifier from a
				// common one without reading every fact that has it.
				var common bool
				if hits, common, _ = s.IdentFacts(ident, l.MaxDF+1); common {
					hits = nil
				}
				hitsFor[ident] = hits
			}
			if len(hits) < 2 || len(hits) > l.MaxDF {
				continue
			}
			for _, id := range hits {
				link(id, give, linked, true)
			}
		}
		for _, id := range near[seed.ID] {
			link(id, give, linked, false)
		}
		for _, id := range kin[seed.ID] {
			link(id, give, linked, false)
		}
	}

	// Load the outside facts, then check them.
	var need []types.FactID
	for id, c := range byID {
		if !c.have {
			need = append(need, id)
		}
	}
	if len(need) > 0 {
		slices.Sort(need)
		if loaded, err := s.GetMany(need); err == nil {
			for _, f := range loaded {
				byID[f.ID].fact, byID[f.ID].have = f, true
			}
		}
	}
	scored := order[:0:0]
	for _, c := range order {
		if !c.have {
			continue
		}
		if c.rank < 0 && (isBookkeeping(c.fact) || (keep != nil && !keep(c.fact))) {
			continue
		}
		if c.near > 0 {
			if weight != nil {
				c.near *= weight(c.fact)
			}
			c.got += c.near
		}
		scored = append(scored, c)
	}
	score := func(c *cand) float64 { return c.base + c.got }
	// Ties go to the ranking's order, then (outside facts) to the id, so
	// the result does not depend on the order links were found in.
	sort.SliceStable(scored, func(i, j int) bool {
		a, b := scored[i], scored[j]
		if sa, sb := score(a), score(b); sa != sb {
			return sa > sb
		}
		if (a.rank < 0) != (b.rank < 0) {
			return a.rank >= 0
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		return a.fact.ID < b.fact.ID
	})

	// Fill the budget, letting at most Cap facts in from below the cut;
	// the rest of those keep their own places behind it.
	var out []types.Fact
	var entered []types.FactID
	in := make(map[types.FactID]bool, budget)
	for _, c := range scored {
		if len(out) == budget {
			break
		}
		if c.rank < 0 || c.rank >= budget {
			if len(entered) >= l.Cap {
				continue
			}
			entered = append(entered, c.fact.ID)
		}
		in[c.fact.ID] = true
		out = append(out, c.fact)
	}
	for _, f := range ranked {
		if len(out) == budget {
			break
		}
		if !in[f.ID] {
			out = append(out, f)
		}
	}
	return out, entered
}

// isBookkeeping reports whether f records sharing activity rather than a
// memory (recall never returns those either).
func isBookkeeping(f types.Fact) bool {
	return f.Metadata["kind"] == "share-event"
}

// cutTo returns the first n facts (all of them when n <= 0).
func cutTo(facts []types.Fact, n int) []types.Fact {
	if n > 0 && len(facts) > n {
		return facts[:n]
	}
	return facts
}

// outsideKeep returns the check a linked fact from outside the ranking
// must pass: the caller's filter, the question's time window (zero when
// recall used none), and, when fold is set, not repeating a fact already
// in pool or linked before it, as foldRepeats reads a repeat; folding
// dropped such repeats from the ranking, and links must not bring them
// back.
func outsideKeep(keep func(types.Fact) bool, win store.TimeWindow, pool []types.Fact, fold bool) func(types.Fact) bool {
	var seen repeatSet
	if fold {
		seen = make(repeatSet, len(pool))
		for _, f := range pool {
			seen.add(f)
		}
	}
	return func(f types.Fact) bool {
		if (keep != nil && !keep(f)) || !win.Contains(f.Timestamp) {
			return false
		}
		if seen != nil {
			if seen.repeats(f) {
				return false
			}
			seen.add(f)
		}
		return true
	}
}

// seedIdents gives the identifiers a seed links through: none when the
// identifier links are off.
func seedIdents(l *IdentLinks, seed types.Fact) []string {
	if l.NoIdents {
		return nil
	}
	return rankterms.Identifiers(seed.Content)
}
