package db

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// RecallExperiment selects opt-in variants of Recall for measurement (the
// no-model retrieval replay). A nil *RecallExperiment, or a zero value, is
// production behaviour exactly. Nothing here reads the environment.
type RecallExperiment struct {
	// CandidateLimit, when > 0, is the per-index candidate limit on the
	// capped (non-full-scan) path, in place of max(2*maxFacts, the
	// down-weight pool). A time window still raises it to
	// windowCandidatePool when it is smaller. Ignored on the full-scan path.
	CandidateLimit int `json:"candidate_limit,omitempty"`

	// NoRecency turns off the recency index's candidates on the capped
	// path. Temporal expansion is unchanged.
	NoRecency bool `json:"no_recency,omitempty"`

	// CappedPath makes Recall take the capped path whatever the store's
	// size, as if FullScanThreshold were 0.
	CappedPath bool `json:"capped_path,omitempty"`

	// DropTimeWords removes time words from the keyword query: a token is a
	// time word when every occurrence of it in the query lies inside a
	// match of one of the temporal patterns (temporalPatterns, which set
	// the temporal hint, plus TimeWordPatterns).
	DropTimeWords bool `json:"drop_time_words,omitempty"`
	// TimeWordPatterns are further patterns whose matches count as time
	// phrases for DropTimeWords (the caller's time-window table).
	TimeWordPatterns []*regexp.Regexp `json:"-"`

	// DropCommonFraction, when > 0, removes from the keyword query every
	// token that matches more than this fraction of the store's facts
	// (document frequency through the FTS index, so after stemming).
	DropCommonFraction float64 `json:"drop_common_fraction,omitempty"`

	// NoUserBoost scores user-written keyword hits like any other hit (a
	// boost of 1 in place of the keyword index's userBoost). It changes
	// keyword scores only, not the keyword index's order, so it has no
	// effect under rank fusion.
	NoUserBoost bool `json:"no_user_boost,omitempty"`

	// Fusion, when "rrf", fuses the index rankings by reciprocal rank (the
	// fusion Recall uses when the embedding index contributed) even when
	// no embedding ranking is present. "" leaves the choice to
	// scoreCombination. Ignored on the no-keyword-index fallback path.
	Fusion string `json:"fusion,omitempty"`

	// RegexSet picks the temporal-hint pattern list (temporalPatterns),
	// which turns on recency candidates and temporal expansion:
	//
	//	""         temporalPatterns, as in production.
	//	"reduced"  temporalPatternsReduced: without the four loose patterns
	//	           (yesterday, last week/month/year/weekday, a bare
	//	           before/after/since, a bare ago).
	RegexSet string `json:"regex_set,omitempty"`

	// TemporalOverride replaces the temporal hint Recall reads from the
	// query (classifyTemporalRegex: it turns on the recency candidates and
	// temporal expansion) with TemporalHint, "" meaning not temporal. The
	// caller's own question classifier sets it (qa's embedding router).
	TemporalOverride bool   `json:"temporal_override,omitempty"`
	TemporalHint     string `json:"temporal_hint,omitempty"`

	// Scope, when non-nil, restricts recall to facts with a membership in
	// one of these projects, the way RecallOptions.Meta restricts it to
	// matching metadata: inside each index before its top-N cut (keyword,
	// recency and the stored embedding vectors), and again exactly on the
	// final list. So the candidates and the cut are taken from in-scope
	// facts only, rather than from the whole store with out-of-scope facts
	// dropped afterwards by the caller's filter. Unlike Meta it does not
	// mark the recall filtered, so each index's candidate pool stays the
	// size it would be without a scope (windowCandidatePool applies only to
	// a time or metadata filter). An empty non-nil list matches nothing.
	Scope []string `json:"scope,omitempty"`
}

// scope returns x's project scope, nil when there is none.
func (x *RecallExperiment) scope() []string {
	if x == nil {
		return nil
	}
	return x.Scope
}

// temporalHint is Recall's temporal hint for query: the override when x
// sets one, else classifyTemporalRegexWith over x's temporalPatterns.
func (x *RecallExperiment) temporalHint(query string) string {
	if x != nil && x.TemporalOverride {
		return x.TemporalHint
	}
	return classifyTemporalRegexWith(x.temporalPatterns(), query)
}

// temporalPatterns returns the temporal-hint pattern list for x. A nil x is
// production.
func (x *RecallExperiment) temporalPatterns() []*regexp.Regexp {
	if x != nil && x.RegexSet == RegexSetReduced {
		return temporalPatternsReduced
	}
	return temporalPatterns
}

// RegexSetReduced is the RegexSet value of the reduced pattern lists.
const RegexSetReduced = "reduced"

// temporalPatternsRemoved are the sources of the temporalPatterns entries
// the "reduced" set leaves out.
var temporalPatternsRemoved = []string{
	`(?i)\byesterday\b`,
	`(?i)\blast\s+(?:week|month|year|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`,
	`(?i)\b(?:before|after|since)\b`,
	`(?i)\bago\b`,
}

// temporalPatternsReduced is temporalPatterns without temporalPatternsRemoved,
// in the same order. It panics at init if a removed source is not in the
// production list, so the two cannot drift apart silently.
var temporalPatternsReduced = withoutPatterns(temporalPatterns, temporalPatternsRemoved)

// withoutPatterns returns list without the patterns whose sources are in
// remove; every source in remove must be present.
func withoutPatterns(list []*regexp.Regexp, remove []string) []*regexp.Regexp {
	drop := make(map[string]bool, len(remove))
	for _, r := range remove {
		drop[r] = true
	}
	var out []*regexp.Regexp
	for _, p := range list {
		if drop[p.String()] {
			delete(drop, p.String())
			continue
		}
		out = append(out, p)
	}
	if len(drop) > 0 {
		panic(fmt.Sprintf("withoutPatterns: %d sources not in the list: %v", len(drop), drop))
	}
	return out
}

// keywordIndex returns idx, or a copy of it without the user boost when x
// asks for that.
func (x *RecallExperiment) keywordIndex(idx keywordIndexer) keywordIndexer {
	if x == nil || !x.NoUserBoost {
		return idx
	}
	if f, ok := idx.(*ftsKeywordIndex); ok {
		c := *f
		c.userBoost = 1
		return &c
	}
	return idx
}

// combination returns the fusion mode for one recall: x's Fusion when set
// and the keyword path scored the candidates, else resolved.
func (x *RecallExperiment) combination(resolved string, fallbackScored bool) string {
	if x == nil || x.Fusion == "" || fallbackScored {
		return resolved
	}
	return x.Fusion
}

func (x *RecallExperiment) filtersTokens() bool {
	return x != nil && (x.DropTimeWords || x.DropCommonFraction > 0)
}

var queryWordRe = regexp.MustCompile(`[a-zA-Z0-9_]+`)

// timeWords returns the lowercased words of query all of whose occurrences
// lie inside a match of one of the patterns.
func timeWords(query string, patterns []*regexp.Regexp) map[string]bool {
	q := strings.ToLower(query)
	var spans [][]int
	for _, p := range patterns {
		spans = append(spans, p.FindAllStringIndex(q, -1)...)
	}
	inside := func(lo, hi int) bool {
		for _, s := range spans {
			if lo >= s[0] && hi <= s[1] {
				return true
			}
		}
		return false
	}
	in := map[string]bool{}
	out := map[string]bool{}
	for _, m := range queryWordRe.FindAllStringIndex(q, -1) {
		w := q[m[0]:m[1]]
		if inside(m[0], m[1]) {
			in[w] = true
		} else {
			out[w] = true
		}
	}
	res := map[string]bool{}
	for w := range in {
		if !out[w] {
			res[w] = true
		}
	}
	return res
}

// docFreqCache memoizes keyword document frequencies per store size. It
// assumes the store's contents do not change at a fixed size, which holds
// for the replay's static stores.
type docFreqCache struct {
	mu sync.Mutex
	n  int
	df map[string]int
}

func (c *docFreqCache) get(db *MemoryDB, storeLen int, tok string) int {
	c.mu.Lock()
	if c.n != storeLen || c.df == nil {
		c.n, c.df = storeLen, map[string]int{}
	}
	if v, ok := c.df[tok]; ok {
		c.mu.Unlock()
		return v
	}
	c.mu.Unlock()
	n, err := db.Store.KeywordMatchCount(quoteFTSToken(tok))
	if err != nil {
		n = 0
	}
	c.mu.Lock()
	c.df[tok] = n
	c.mu.Unlock()
	return n
}

// experimentTokens returns the keyword query tokens under x and the tokens
// it dropped. It never drops every token: when the filters would leave
// none, it keeps the tokens left by DropTimeWords (or all of them when that
// leaves none too) and, if DropCommonFraction is set, only the one with
// the lowest document frequency among those.
func (db *MemoryDB) experimentTokens(query string, storeLen int, x *RecallExperiment) (kept, dropped []string) {
	tokens := llm.FilterQueryTokens(query)
	if len(tokens) == 0 {
		return tokens, nil
	}
	afterTime := tokens
	if x.DropTimeWords {
		tw := timeWords(query, append(append([]*regexp.Regexp{}, x.temporalPatterns()...), x.TimeWordPatterns...))
		afterTime = nil
		for _, t := range tokens {
			if !tw[t] {
				afterTime = append(afterTime, t)
			}
		}
	}
	final := afterTime
	if x.DropCommonFraction > 0 && storeLen > 0 {
		max := x.DropCommonFraction * float64(storeLen)
		final = nil
		for _, t := range afterTime {
			if float64(db.dfCache.get(db, storeLen, t)) <= max {
				final = append(final, t)
			}
		}
	}
	if len(final) == 0 {
		pool := afterTime
		if len(pool) == 0 {
			pool = tokens
		}
		if x.DropCommonFraction > 0 && storeLen > 0 {
			best, bestDF := pool[0], -1
			for _, t := range pool {
				if df := db.dfCache.get(db, storeLen, t); bestDF < 0 || df < bestDF {
					best, bestDF = t, df
				}
			}
			final = []string{best}
		} else {
			final = pool
		}
	}
	keep := map[string]bool{}
	for _, t := range final {
		keep[t] = true
	}
	for _, t := range tokens {
		if !keep[t] {
			dropped = append(dropped, t)
		}
	}
	return final, dropped
}
