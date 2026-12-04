package db

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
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

	// UserBoost, when > 0, replaces the keyword index's user boost (2) with
	// this factor; 1 is the same as NoUserBoost, which wins when both are
	// set. Like NoUserBoost it changes keyword scores only, so it has no
	// effect under rank fusion unless FusionWeights restores the boost.
	UserBoost float64 `json:"user_boost,omitempty"`

	// UserBoostNoToolStore keeps the user boost only while the store holds
	// no tool-output facts (source "tool"); when it holds any, the recall
	// is scored as under NoUserBoost. The store is probed once per Recall
	// (FactStore.HasSource, one index lookup), not cached, so a store that
	// gains or loses its tool facts is read as it stands.
	UserBoostNoToolStore bool `json:"user_boost_no_tool_store,omitempty"`

	// UserBoostProvenance narrows which facts take the user boost, by where
	// a user turn's text came from (injected.Classify):
	//
	//	""               production: user-sourced facts, and any fact whose
	//	                 content carries "[user]", except turns that open
	//	                 with injected framing.
	//	"person"         user-sourced facts a person typed. Production now
	//	                 drops injected turns too, so this differs from it
	//	                 only in ignoring "[user]" on other sources.
	//	"agent-message"  user-sourced facts that are messages from other
	//	                 agents only (the reverse, for contrast).
	//
	// Under either mode the "[user]" content tag no longer counts. The
	// factor is unchanged (UserBoost, or 2); NoUserBoost still wins.
	UserBoostProvenance string `json:"user_boost_provenance,omitempty"`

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

	// FusionWeights makes the user boost and the caller's Downweight act
	// under rank fusion ("rrf") as they act under score fusion. Under
	// score fusion the keyword index's user boost and Downweight both
	// multiply a fact's score, so they move it in the ranking. Under rank
	// fusion the keyword list enters by its BM25 order, which the boost
	// does not change, so the boost has no effect; Downweight still
	// multiplies the fused score, but the fused scores sit in a narrow
	// band, so the same factor moves a fact less far. Modes:
	//
	//	""        production.
	//	"lists"   before the merge, order the keyword list by its score
	//	          (user boost included) times Downweight, and the embedding
	//	          list by its score times the user boost times Downweight;
	//	          Downweight is then not applied again to the fused score.
	//	"fused"   after the merge, multiply the fused score of a user fact
	//	          by the user boost, next to Downweight's factor.
	//
	// Both leave score fusion unchanged: they act only when the recall
	// fuses by rank.
	FusionWeights string `json:"fusion_weights,omitempty"`

	// NoTemporalExpansion turns off temporal expansion: when the query
	// carries a temporal hint, Recall adds the store-time neighbours of its
	// top five facts to the ranking. The hint's other effect, the recency
	// candidates on the capped path, is NoRecency.
	NoTemporalExpansion bool `json:"no_temporal_expansion,omitempty"`

	// NoFloorPad turns off the full-scan floor: below FullScanThreshold,
	// Recall gives every fact no index matched a floor score, so a recall
	// with fewer matches than maxFacts is filled up with unmatched facts.
	// Without it the ranking holds the matched facts only.
	NoFloorPad bool `json:"no_floor_pad,omitempty"`

	// RecencyHalfLife, when > 0, lifts newer facts. After the index scores
	// are fused and the caller's Downweight is applied, and before the
	// ranking is sorted, each candidate's score is multiplied by
	// RecencyLift(age, RecencyHalfLife): 2 for a fact written at
	// RecencyNow, 1.5 one half-life earlier, falling towards 1 for old
	// facts. The candidate pool is unchanged, so the lift only reorders
	// what the indexes (and the recency candidates, when the query's
	// temporal hint turns them on) already found. Facts the full-scan floor
	// padded in are not lifted, so they stay below every matched fact.
	// 0 is production.
	RecencyHalfLife time.Duration `json:"recency_half_life,omitempty"`
	// RecencyNow is the time a fact's age is measured from (the question's
	// time); zero means the time of the recall.
	RecencyNow time.Time `json:"recency_now,omitempty"`
	// RecencyWeight scales the lift's recency term: the factor becomes
	// 1 + RecencyWeight * 2^(-age/RecencyHalfLife). 0 means 1 (the full
	// lift above).
	RecencyWeight float64 `json:"recency_weight,omitempty"`

	// WeightedPool cuts each index's candidate pool by the score the
	// ranking will use, not by the index's own score. In production the
	// keyword and embedding indexes each hand over their top N by their
	// own score, and the caller's Downweight multiplies the fused score
	// afterwards; a class Downweight demotes can then fill the pool, so
	// the facts it would rank above are never candidates. Under
	// WeightedPool each index's pool is its top N by its score times
	// Downweight's factor (weightedPool), taken from a deeper read of the
	// index; the pool keeps the index's order and scores, so the factor is
	// still applied once, after fusion, as before. Only which facts enter
	// the pool changes. It acts on the capped path when Downweight is set;
	// a full scan already takes every fact. false is production.
	WeightedPool bool `json:"weighted_pool,omitempty"`

	// Location, when set with a Strength > 0 and a Cwd, multiplies each
	// matched candidate's score by Location.Weight of its metadata, in the
	// same pass as RecencyHalfLife's lift and before the ranking is sorted.
	// Like the lift it only reorders the candidates the indexes found, and
	// facts the full-scan floor padded in keep the floor. nil is production.
	Location *LocationPrior `json:"location,omitempty"`

	// EmbeddingWeight, when > 0, replaces the embedding index's weight in
	// rank fusion (MemoryConfig.SemanticWeight, 0.4 by default, against
	// the keyword index's 0.4 and the temporal index's 0.2). It acts only
	// when an embedding index is configured and the recall fuses by rank.
	// 0 is production.
	EmbeddingWeight float64 `json:"embedding_weight,omitempty"`

	// EmbeddingCandidates, when > 0, is the embedding index's candidate
	// limit on the capped path, in place of the per-index limit the other
	// indexes use. Ignored on the full-scan path, where every index ranks
	// the whole store. 0 is production.
	EmbeddingCandidates int `json:"embedding_candidates,omitempty"`

	// TrigramWeight, when > 0, adds a candidate source: an in-memory index
	// of character trigrams ranks facts by the query's trigrams they hold,
	// each weighted by its rarity in the store, and the ranking is fused
	// with the keyword and embedding rankings at this weight (against the
	// keyword index's 0.4). It catches identifier fragments, partial paths,
	// and spelling or word-form variants the word-level keyword index
	// misses. 0 is production (no trigram index is built).
	TrigramWeight float64 `json:"trigram_weight,omitempty"`

	// TrigramCandidates, when > 0, is the trigram source's candidate limit
	// on the capped path, in place of the per-index limit.
	TrigramCandidates int `json:"trigram_candidates,omitempty"`
}

// trigramOn reports whether x adds the trigram candidate source.
func (x *RecallExperiment) trigramOn() bool { return x != nil && x.TrigramWeight > 0 }

// trigramLimit returns the trigram source's candidate limit under x:
// TrigramCandidates on the capped path when set, else def.
func (x *RecallExperiment) trigramLimit(def int, fullScan bool) int {
	if x == nil || x.TrigramCandidates <= 0 || fullScan {
		return def
	}
	return x.TrigramCandidates
}

// embeddingWeight returns the embedding index's rank-fusion weight under x:
// EmbeddingWeight when set, else def.
func (x *RecallExperiment) embeddingWeight(def float64) float64 {
	if x == nil || x.EmbeddingWeight <= 0 {
		return def
	}
	return x.EmbeddingWeight
}

// embeddingLimit returns the embedding index's candidate limit under x:
// EmbeddingCandidates on the capped path when set, else def.
func (x *RecallExperiment) embeddingLimit(def int, fullScan bool) int {
	if x == nil || x.EmbeddingCandidates <= 0 || fullScan {
		return def
	}
	return x.EmbeddingCandidates
}

// locationPrior returns x's location prior when it changes scores, else nil.
func (x *RecallExperiment) locationPrior() *LocationPrior {
	if x == nil || !x.Location.on() {
		return nil
	}
	return x.Location
}

// weightsPool reports whether Recall cuts index pools by weighted score
// under x (WeightedPool).
func (x *RecallExperiment) weightsPool(downweight func(types.Fact) float64, fullScan bool) bool {
	return x != nil && x.WeightedPool && downweight != nil && !fullScan
}

// weightedPool returns the n candidates of one index with the highest
// score times downweight's factor, in the index's order and with the
// index's scores. query(limit) returns the index's top limit, best first;
// it is read 4n deep, then four times deeper each round, until the
// candidates not yet read cannot reach the n-th weighted score or the
// index has nothing more. maxBoost bounds how far a hit's score can sit
// above that of a hit read before it (the keyword index's user boost, 1
// for an index whose scores fall monotonically). Downweight's factors are
// demotions (at most 1); a factor above 1 voids the bound, and the index
// is then read to the end. A negative score is divided by the factor, as
// in weightRankings, so a demotion still lowers it. Ties keep the index's
// order. depth is how many hits the last read returned.
func (db *MemoryDB) weightedPool(n int, query func(limit int) []types.ScoredFact, maxBoost float64, downweight func(types.Fact) float64) (pool []types.ScoredFact, depth int, err error) {
	if maxBoost < 1 {
		maxBoost = 1
	}
	weights := map[types.FactID]float64{}
	boosts := false
	for limit := 4 * n; ; limit *= 4 {
		list := query(limit)
		var missing []types.FactID
		for _, sf := range list {
			if _, ok := weights[sf.FactID]; !ok {
				missing = append(missing, sf.FactID)
				weights[sf.FactID] = 1 // a fact the store lacks keeps its score
			}
		}
		if len(missing) > 0 {
			facts, err := db.Store.GetMany(missing)
			if err != nil {
				return nil, len(list), err
			}
			for _, f := range facts {
				w := downweight(f)
				weights[f.ID] = w
				if w > 1 {
					boosts = true
				}
			}
		}
		exhausted := len(list) < limit
		if len(list) <= n {
			return list, len(list), nil
		}
		key := make([]float64, len(list))
		order := make([]int, len(list))
		for i, sf := range list {
			w, s := weights[sf.FactID], sf.Score
			if s >= 0 || w <= 0 {
				key[i] = s * w
			} else {
				key[i] = s / w
			}
			order[i] = i
		}
		sort.SliceStable(order, func(a, b int) bool { return key[order[a]] > key[order[b]] })
		nth := key[order[n-1]]
		// An unread hit scores at most the last read hit's score times
		// maxBoost, and its factor is at most 1.
		bound := list[len(list)-1].Score
		if bound > 0 {
			bound *= maxBoost
		}
		if exhausted || (!boosts && bound < nth) {
			keep := order[:n]
			sort.Ints(keep)
			pool = make([]types.ScoredFact, n)
			for i, j := range keep {
				pool[i] = list[j]
			}
			return pool, len(list), nil
		}
	}
}

// RecencyLift is the factor RecencyHalfLife multiplies a fact's score by:
// 1 + 2^(-age/halfLife), with a negative age (a fact stamped after the
// question) read as 0. 1 when halfLife <= 0.
func RecencyLift(age, halfLife time.Duration) float64 {
	if halfLife <= 0 {
		return 1
	}
	if age < 0 {
		age = 0
	}
	return 1 + math.Exp2(-float64(age)/float64(halfLife))
}

// WeightedRecencyLift is RecencyLift with its recency term scaled by
// weight: 1 + weight*(RecencyLift(age, halfLife)-1).
func WeightedRecencyLift(age, halfLife time.Duration, weight float64) float64 {
	return 1 + weight*(RecencyLift(age, halfLife)-1)
}

// recencyLifts reports whether Recall lifts newer facts under x, the time
// ages are measured from, and the weight of the recency term.
func (x *RecallExperiment) recencyLifts() (time.Duration, time.Time, float64, bool) {
	if x == nil || x.RecencyHalfLife <= 0 {
		return 0, time.Time{}, 0, false
	}
	now := x.RecencyNow
	if now.IsZero() {
		now = time.Now()
	}
	w := x.RecencyWeight
	if w <= 0 {
		w = 1
	}
	return x.RecencyHalfLife, now, w, true
}

// expands reports whether Recall runs temporal expansion under x.
func (x *RecallExperiment) expands() bool { return x == nil || !x.NoTemporalExpansion }

// floorPads reports whether Recall pads a full scan with the floor under x.
func (x *RecallExperiment) floorPads() bool { return x == nil || !x.NoFloorPad }

// FusionWeights values.
const (
	FusionWeightsLists = "lists"
	FusionWeightsFused = "fused"
)

// fusionWeights returns x's FusionWeights mode for a recall fused by
// combination, "" unless that is "rrf".
func (x *RecallExperiment) fusionWeights(combination string) string {
	if x == nil || combination != "rrf" {
		return ""
	}
	return x.FusionWeights
}

// isUserFact mirrors ftsKeywordIndex.isUser for a whole fact under the
// keyword index's provenance mode (userBoosted).
func isUserFact(f types.Fact, provenance string) bool {
	return userBoosted(f.Source, f.Content, provenance)
}

// keywordProvenance is idx's user-boost provenance mode, "" when it has
// none (production).
func keywordProvenance(idx keywordIndexer) string {
	if f, ok := idx.(*ftsKeywordIndex); ok {
		return f.provenance
	}
	return ""
}

// keywordUserBoost is idx's user boost, 1 when it has none.
func keywordUserBoost(idx keywordIndexer) float64 {
	if f, ok := idx.(*ftsKeywordIndex); ok && f.userBoost > 0 {
		return f.userBoost
	}
	return 1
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

// forStore returns x, or a copy of it with NoUserBoost set when
// UserBoostNoToolStore is set and hasTool reports that the store holds
// tool-output facts. hasTool is called only when UserBoostNoToolStore is
// set; its answer is returned as checked (nil when not called).
func (x *RecallExperiment) forStore(hasTool func() (bool, error)) (*RecallExperiment, *bool, error) {
	if x == nil || !x.UserBoostNoToolStore {
		return x, nil, nil
	}
	found, err := hasTool()
	if err != nil {
		return x, nil, err
	}
	if !found {
		return x, &found, nil
	}
	c := *x
	c.NoUserBoost = true
	return &c, &found, nil
}

// keywordIndex returns idx, or a copy of it with x's user boost when x
// sets one (NoUserBoost, UserBoost or UserBoostProvenance).
func (x *RecallExperiment) keywordIndex(idx keywordIndexer) keywordIndexer {
	if x == nil || (!x.NoUserBoost && x.UserBoost <= 0 && x.UserBoostProvenance == "") {
		return idx
	}
	if f, ok := idx.(*ftsKeywordIndex); ok {
		c := *f
		if x.UserBoost > 0 {
			c.userBoost = x.UserBoost
		}
		if x.NoUserBoost {
			c.userBoost = 1
		}
		c.provenance = x.UserBoostProvenance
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

// weightRankings reorders the keyword and embedding rankings for
// RecallExperiment.FusionWeights "lists": each by its own score times the
// fact's weight, best first, ties keeping their index order. The weight is
// downweight's factor (1 when it is nil), and for the embedding list also
// the user boost for a user fact (the keyword scores already carry it). A
// negative score is divided by the weight instead, so a demotion still
// lowers it.
// Only the order changes; the scores in contributions are left as they are.
func (db *MemoryDB) weightRankings(rankings map[string][]types.FactID, contributions map[string]map[types.FactID]float64, userBoost float64, provenance string, downweight func(types.Fact) float64) error {
	kw, emb := rankings["keyword"], rankings["embedding"]
	if len(kw) == 0 && len(emb) == 0 {
		return nil
	}
	seen := make(map[types.FactID]bool, len(kw)+len(emb))
	ids := make([]types.FactID, 0, len(kw)+len(emb))
	for _, list := range [][]types.FactID{kw, emb} {
		for _, id := range list {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	facts, err := db.Store.GetMany(ids)
	if err != nil {
		return err
	}
	weight := make(map[types.FactID]float64, len(facts))
	user := make(map[types.FactID]bool, len(facts))
	for _, f := range facts {
		w := 1.0
		if downweight != nil {
			w = downweight(f)
		}
		weight[f.ID] = w
		user[f.ID] = isUserFact(f, provenance)
	}
	reorder := func(name string, boost bool) {
		order, scores := rankings[name], contributions[name]
		if len(order) == 0 {
			return
		}
		key := make(map[types.FactID]float64, len(order))
		for _, id := range order {
			w, ok := weight[id]
			if !ok {
				w = 1
			}
			if boost && user[id] {
				w *= userBoost
			}
			// A negative score (cosine) is moved away from zero by a
			// demotion, not towards it.
			if s := scores[id]; s >= 0 || w <= 0 {
				key[id] = s * w
			} else {
				key[id] = s / w
			}
		}
		sorted := append([]types.FactID(nil), order...)
		sort.SliceStable(sorted, func(i, j int) bool { return key[sorted[i]] > key[sorted[j]] })
		rankings[name] = sorted
	}
	reorder("keyword", false)
	reorder("embedding", true)
	return nil
}
