package qa

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/types"
)

// LocalityEnv names the environment variable the replays read to turn on
// Experiment.Locality (ParseLocality gives its syntax). The qa package never
// reads it itself.
const LocalityEnv = "SHMEM_EXP_LOCALITY"

// Locality lets score flow from the top-ranked facts to the facts linked to
// them before the budget cut, so facts that answer a question together (the
// steps of one procedure, a decision and its context) can enter the budget
// even when each matches the question weakly on its own. The budget does
// not grow: facts lifted above the cut push the lowest-scored ones out.
//
// Scores are rank based: the fact at place r of the ranking scores
// 1/(60+r) (the reciprocal-rank form the fusion already uses). Each of the
// top Seeds facts passes Alpha times its score to every fact linked to it,
// once per seed; a fact's new score is its own plus what it receives, and
// the list is sorted again. Two kinds of link:
//
//   - session: both facts carry the same session_id and lie within Span
//     places of each other in the store's time order;
//   - identifier: both contain the same rare identifier (a path, a hex hash,
//     an issue or pull request number, a snake_case or camelCase name) that
//     at most MaxDF facts in the store contain.
//
// A linked fact may come from outside the ranking; it then has no score of
// its own and passes the caller's filter before it may enter. At most Cap
// facts from below the cut (or outside the ranking) enter the budget.
type Locality struct {
	// Seeds is how many of the top facts pass score.
	Seeds int `json:"seeds"`
	// Span is how many places on each side of a seed, in store time order,
	// a same-session fact may sit (0 turns session links off).
	Span int `json:"span"`
	// MaxDF is the most facts an identifier may appear in and still link
	// (0 turns identifier links off).
	MaxDF int `json:"max_df"`
	// Alpha is the share of a seed's score each linked fact receives.
	Alpha float64 `json:"alpha"`
	// Cap is the most facts from below the cut that may enter the budget.
	Cap int `json:"cap"`
	// InListOnly, when set, links only facts already in the ranking.
	InListOnly bool `json:"in_list_only,omitempty"`
	// Tail places the lifted facts after the facts ranked on their own,
	// in send order, instead of sorting them in (ParseLocTail gives the
	// modes). Empty sorts them in.
	Tail string `json:"tail,omitempty"`
}

// LocTailEnv names the environment variable the replays read to set
// Locality.Tail (ParseLocTail gives its values). The qa package never
// reads it itself.
const LocTailEnv = "SHMEM_EXP_LOC_TAIL"

// Locality.Tail modes.
const (
	// LocTailPre orders the budget at the locality step: the facts that
	// kept their place in rank order, then the lifted facts. Later cuts
	// (the parent link, the token budget) see that order, so they drop
	// lifted facts first.
	LocTailPre = "pre"
	// LocTailPost leaves every cut as without Tail and, once the token
	// budget is fitted, moves the lifted facts that were sent to the end:
	// the same facts are sent, in a different order.
	LocTailPost = "post"
	// LocTailPostOwn is LocTailPost with the other sent facts also put
	// back in their order before the locality step (parent-linked facts
	// stay behind the fact they follow).
	LocTailPostOwn = "post-own"
)

// ParseLocTail checks a Locality.Tail mode; empty is off.
func ParseLocTail(v string) (string, error) {
	switch v = strings.TrimSpace(v); v {
	case "", LocTailPre, LocTailPost, LocTailPostOwn:
		return v, nil
	}
	return "", fmt.Errorf("loc tail %q: want %s, %s or %s", v, LocTailPre, LocTailPost, LocTailPostOwn)
}

// tailOrder returns sent with the entered facts moved to the end, in their
// order. For LocTailPostOwn the rest are ordered by preRank, each fact in
// attached (parent-linked) kept behind the fact before it; when a fact to
// order has no preRank the order is LocTailPost's.
func (l *Locality) tailOrder(sent []types.Fact, entered []types.FactID, preRank map[types.FactID]int, attached map[types.FactID]bool) []types.Fact {
	if l == nil || (l.Tail != LocTailPost && l.Tail != LocTailPostOwn) || len(entered) == 0 {
		return sent
	}
	in := make(map[types.FactID]bool, len(entered))
	for _, id := range entered {
		in[id] = true
	}
	var tail []types.Fact
	var blocks [][]types.Fact
	for _, f := range sent {
		switch {
		case in[f.ID]:
			tail = append(tail, f)
		case attached[f.ID] && len(blocks) > 0:
			blocks[len(blocks)-1] = append(blocks[len(blocks)-1], f)
		default:
			blocks = append(blocks, []types.Fact{f})
		}
	}
	if l.Tail == LocTailPostOwn {
		ok := true
		for _, b := range blocks {
			if _, has := preRank[b[0].ID]; !has {
				ok = false
				break
			}
		}
		if ok {
			sort.SliceStable(blocks, func(i, j int) bool { return preRank[blocks[i][0].ID] < preRank[blocks[j][0].ID] })
		}
	}
	out := make([]types.Fact, 0, len(sent))
	for _, b := range blocks {
		out = append(out, b...)
	}
	return append(out, tail...)
}

// ParseLocality reads "seeds:span:max_df:alpha:cap[:inlist]", for example
// "20:10:20:0.25:20". An empty string is off (nil).
func ParseLocality(v string) (*Locality, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) != 5 && len(parts) != 6 {
		return nil, fmt.Errorf("locality %q: want seeds:span:max_df:alpha:cap[:inlist]", v)
	}
	var ints [5]int
	for i, p := range parts[:5] {
		if i == 3 {
			continue
		}
		x, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || x < 0 {
			return nil, fmt.Errorf("locality %q: seeds, span, max_df and cap must be integers >= 0", v)
		}
		ints[i] = x
	}
	a, err := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
	if err != nil || a <= 0 {
		return nil, fmt.Errorf("locality %q: alpha must be a positive number", v)
	}
	l := &Locality{Seeds: ints[0], Span: ints[1], MaxDF: ints[2], Alpha: a, Cap: ints[4]}
	if l.Seeds == 0 || l.Cap == 0 || (l.Span == 0 && l.MaxDF == 0) {
		return nil, fmt.Errorf("locality %q: seeds and cap must be positive, and span or max_df", v)
	}
	if len(parts) == 6 {
		if strings.TrimSpace(parts[5]) != "inlist" {
			return nil, fmt.Errorf("locality %q: the sixth field may only be inlist", v)
		}
		l.InListOnly = true
	}
	return l, nil
}

// locality returns the experiment's setting, nil when off.
func (e *Experiment) locality() *Locality {
	if e == nil || e.Locality == nil || e.Locality.Seeds <= 0 {
		return nil
	}
	return e.Locality
}

// LocalityTrace records what Experiment.Locality did for one question.
type LocalityTrace struct {
	// Entered lists the facts lifted into the budget from below the cut
	// or from outside the ranking.
	Entered []types.FactID `json:"entered,omitempty"`
	// Outside counts how many of Entered were not in the ranking.
	Outside int `json:"outside"`
	// BySession and ByIdentifier count Entered by the kind of link that
	// gave each fact the most score.
	BySession    int `json:"by_session"`
	ByIdentifier int `json:"by_identifier"`
	// Identifiers is how many distinct rare identifiers linked.
	Identifiers int `json:"identifiers"`
}

// identifierRE finds identifier-like tokens: paths, hex hashes, #numbers,
// snake_case and camelCase names.
var identifierRE = regexp.MustCompile(`(?:[\w.-]+/)+[\w.-]+|\b[0-9a-f]{7,40}\b|#\d{2,6}\b|\b[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+\b|\b[a-z]+[A-Z][A-Za-z0-9]*\b|\b[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*\b`)

// maxIdentifiersPerSeed bounds the document-frequency lookups per seed.
const maxIdentifiersPerSeed = 24

// identifiers returns the distinct identifier tokens in content, as FTS
// phrase words (lowercased alphanumeric runs), longest first.
func identifiers(content string) [][]string {
	seen := map[string]bool{}
	var out [][]string
	for _, m := range identifierRE.FindAllString(content, -1) {
		if isHexOnly(m) && !strings.ContainsAny(m, "0123456789") {
			continue // a plain word of hex letters, not a hash
		}
		words := strings.FieldsFunc(strings.ToLower(m), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		if len(words) == 0 {
			continue
		}
		key := strings.Join(words, " ")
		if seen[key] || len(key) < 4 {
			continue
		}
		seen[key] = true
		out = append(out, words)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return len(strings.Join(out[i], " ")) > len(strings.Join(out[j], " "))
	})
	if len(out) > maxIdentifiersPerSeed {
		out = out[:maxIdentifiersPerSeed]
	}
	return out
}

func isHexOnly(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// phraseMatch is the FTS5 MATCH expression for one identifier's words.
func phraseMatch(words []string) string {
	return `"` + strings.Join(words, " ") + `"`
}

// localityStore is what propagate needs from the store; *store.FactStore
// provides it.
type localityStore interface {
	Neighbors(id types.FactID, window int) ([]types.FactID, error)
	GetMany(ids []types.FactID) ([]types.Fact, error)
	KeywordMatchIDs(match string, limit int) ([]types.FactID, error)
}

const localityLink = 60.0

// propagate returns ranked re-ordered after the seeds pass score to the
// facts linked to them (see Locality), with linked facts from outside the
// ranking added where they score; keep is the caller's filter for those.
// The list keeps its length plus any outside facts that entered the
// budget, so a later cut (the parent link's) still sees its competitors.
func (l *Locality) propagate(s localityStore, ranked []types.Fact, budget int, keep func(types.Fact) bool) ([]types.Fact, *LocalityTrace) {
	tr := &LocalityTrace{}
	if l == nil || s == nil || len(ranked) == 0 || budget <= 0 {
		return ranked, tr
	}
	type cand struct {
		fact            types.Fact
		have            bool // fact loaded
		rank            int  // -1 when outside the ranking
		base, sess, ids float64
		// sessBy is the score given by session links, by the seed's
		// session; only the fact's own session counts (resolved below).
		sessBy map[string]float64
	}
	byID := make(map[types.FactID]*cand, len(ranked))
	order := make([]*cand, 0, len(ranked))
	for i, f := range ranked {
		c := &cand{fact: f, have: true, rank: i, base: 1 / (localityLink + float64(i))}
		byID[f.ID] = c
		order = append(order, c)
	}
	get := func(id types.FactID) *cand {
		if c, ok := byID[id]; ok {
			return c
		}
		if l.InListOnly {
			return nil
		}
		c := &cand{rank: -1}
		byID[id] = c
		order = append(order, c)
		return c
	}
	matched := map[string][]types.FactID{}
	linkedIDs := map[string]bool{}
	nSeeds := min(l.Seeds, len(ranked))
	for i := 0; i < nSeeds; i++ {
		seed := ranked[i]
		give := l.Alpha / (localityLink + float64(i))
		got := map[types.FactID]bool{seed.ID: true}
		if sess := seed.Metadata["session_id"]; l.Span > 0 && sess != "" {
			if ids, err := s.Neighbors(seed.ID, l.Span); err == nil {
				for _, id := range ids {
					if got[id] {
						continue
					}
					if c := get(id); c != nil {
						got[id] = true
						if c.sessBy == nil {
							c.sessBy = map[string]float64{}
						}
						c.sessBy[sess] += give
					}
				}
			}
		}
		if l.MaxDF > 0 {
			for _, words := range identifiers(seed.Content) {
				m := phraseMatch(words)
				hits, ok := matched[m]
				if !ok {
					// One more than MaxDF tells a rare identifier from a
					// common one without counting every match.
					var err error
					if hits, err = s.KeywordMatchIDs(m, l.MaxDF+1); err != nil {
						hits = nil
					}
					matched[m] = hits
				}
				if len(hits) < 2 || len(hits) > l.MaxDF {
					continue
				}
				linkedIDs[m] = true
				for _, id := range hits {
					if got[id] {
						continue
					}
					if c := get(id); c != nil {
						got[id] = true
						c.ids += give
					}
				}
			}
		}
	}
	tr.Identifiers = len(linkedIDs)

	// Load the outside facts that could enter, then check them.
	var need []types.FactID
	for id, c := range byID {
		if !c.have {
			need = append(need, id)
		}
	}
	if len(need) > 0 {
		sort.Slice(need, func(i, j int) bool { return need[i] < need[j] })
		if loaded, err := s.GetMany(need); err == nil {
			for _, f := range loaded {
				byID[f.ID].fact, byID[f.ID].have = f, true
			}
		}
	}
	// Session links count only between facts of one session (the store's
	// time order interleaves sessions).
	for _, c := range order {
		if c.have && c.sessBy != nil {
			c.sess = c.sessBy[c.fact.Metadata["session_id"]]
		}
	}
	out := order[:0:0]
	for _, c := range order {
		if !c.have || (c.rank < 0 && (c.sess+c.ids == 0 || (keep != nil && !keep(c.fact)))) {
			continue
		}
		out = append(out, c)
	}
	score := func(c *cand) float64 { return c.base + c.sess + c.ids }
	// Ties go to the ranking's order, then (outside facts) to the id, so
	// the result does not depend on the order links were found in.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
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

	// Cap the entrants: keep the first Cap from below the cut, send the
	// rest back to their own places.
	cut := min(budget, len(out))
	entered := 0
	var final []*cand
	for _, c := range out {
		if len(final) < cut && (c.rank < 0 || c.rank >= budget) {
			if entered >= l.Cap {
				continue
			}
			entered++
			tr.Entered = append(tr.Entered, c.fact.ID)
			if c.rank < 0 {
				tr.Outside++
			}
			if c.sess >= c.ids {
				tr.BySession++
			} else {
				tr.ByIdentifier++
			}
		}
		final = append(final, c)
	}
	// Facts beyond the cut: the in-ranking ones keep the ranking's order
	// (the parent link draws its competitors from them); outside facts
	// that did not enter are dropped.
	head := final
	if len(head) > cut {
		head = head[:cut]
	}
	if l.Tail == LocTailPre {
		// The facts that kept their place, in rank order, then the lifted
		// facts in the order they scored.
		var own, lifted []*cand
		for _, c := range head {
			if c.rank >= 0 && c.rank < budget {
				own = append(own, c)
			} else {
				lifted = append(lifted, c)
			}
		}
		sort.SliceStable(own, func(i, j int) bool { return own[i].rank < own[j].rank })
		head = append(own, lifted...)
	}
	inHead := make(map[types.FactID]bool, len(head))
	res := make([]types.Fact, 0, len(ranked)+tr.Outside)
	for _, c := range head {
		inHead[c.fact.ID] = true
		res = append(res, c.fact)
	}
	for _, f := range ranked {
		if !inHead[f.ID] {
			res = append(res, f)
		}
	}
	return res, tr
}
