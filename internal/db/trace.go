package db

import (
	"regexp"
	"sort"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// DefaultTraceTopK caps each per-stage list in a RecallTrace when the
// trace's TopK is zero. Full-scan stores rank every fact, so an uncapped
// trace would record the whole store several times over.
const DefaultTraceTopK = 500

// RecallTrace records what one MemoryDB.Recall did and why: the limits it
// chose, each index's candidates and scores, how they were fused, and which
// facts each later stage added or removed. It is opt-in diagnostics: set
// RecallOptions.Trace to a non-nil value and Recall fills it. A nil trace
// costs one pointer check per stage.
//
// Recall overwrites every field except TopK on entry, so one value can be
// reused across calls. Per-stage lists are capped at TopK entries (see
// DefaultTraceTopK); the matching Total fields always carry the full
// count. All lists are recorded in a deterministic order: ranked lists
// best-first with fact-ID tie-breaks, unranked sets by fact ID.
type RecallTrace struct {
	// TopK caps each per-stage list (0 = DefaultTraceTopK). Set by the
	// caller; Recall leaves it as given.
	TopK int `json:"top_k,omitempty"`

	Query       string `json:"query"`
	MaxFacts    int    `json:"max_facts"`
	TokenBudget int    `json:"token_budget,omitempty"`

	StoreLen          int  `json:"store_len"`
	FullScanThreshold int  `json:"full_scan_threshold"`
	FullScan          bool `json:"full_scan"`
	// IndexLimit is maxFacts*2, widened to the down-weight candidate pool
	// when one applies. PerIndexLimit is what each index was actually asked
	// for: IndexLimit, raised to the window pool when filtered, or the whole
	// store under full scan.
	IndexLimit    int  `json:"index_limit"`
	PerIndexLimit int  `json:"per_index_limit"`
	Filtered      bool `json:"filtered"`

	Since         time.Time `json:"since,omitzero"`
	Before        time.Time `json:"before,omitzero"`
	MetaFilter    bool      `json:"meta_filter,omitempty"`
	DownweightSet bool      `json:"downweight_set,omitempty"`
	CandidatePool int       `json:"candidate_pool,omitempty"`

	// TemporalHint is the lowercased phrase classifyTemporalRegex matched
	// ("" when none did). TemporalPatternIndex is that pattern's position in
	// the temporal pattern list (-1 when none matched).
	TemporalHint         string `json:"temporal_hint,omitempty"`
	TemporalPatternIndex int    `json:"temporal_pattern_index"`
	TemporalPattern      string `json:"temporal_pattern,omitempty"`

	// StoreHasTool is whether the store held tool-output facts, set only
	// when RecallExperiment.UserBoostNoToolStore probed it (true means the
	// user boost was off for this recall).
	StoreHasTool *bool `json:"store_has_tool,omitempty"`

	// Keyword is nil when there is no keyword index. Recency is nil unless
	// the recency index contributed candidates (indexed path with a
	// temporal hint). Embedding is nil without an embedding index.
	Keyword   *KeywordTrace `json:"keyword,omitempty"`
	Recency   *IndexTrace   `json:"recency,omitempty"`
	Embedding *IndexTrace   `json:"embedding,omitempty"`
	// Trigram is nil unless RecallExperiment.TrigramWeight is set;
	// TrigramMs is its query time (index build excluded),
	// left out of the JSON form like KeywordMs.
	Trigram   *IndexTrace `json:"trigram,omitempty"`
	TrigramMs float64     `json:"-"`
	// KeywordMs is the time the keyword index took, in milliseconds
	// (RecallExperiment.WeightedPool's deeper reads included). It varies
	// from run to run, so it is left out of the JSON form.
	KeywordMs float64 `json:"-"`

	// Combination is the fusion mode used ("max", "sum", "weighted", or
	// "rrf"); RRFK is the damping constant when it is "rrf".
	Combination string `json:"combination"`
	RRFK        int    `json:"rrf_k,omitempty"`

	// FallbackScored reports the no-keyword-index full-scan path, which
	// scores every fact with llm.ScoreRelevanceSimple; FallbackScoredCount is
	// how many it scored.
	FallbackScored      bool `json:"fallback_scored,omitempty"`
	FallbackScoredCount int  `json:"fallback_scored_count,omitempty"`

	// Floor is the score given to facts no index matched on the full-scan
	// path, and FloorPadded how many facts got it (0 when the floor did not
	// apply).
	Floor       float64 `json:"floor,omitempty"`
	FloorPadded int     `json:"floor_padded,omitempty"`

	// NoMatchFallback reports that nothing matched and every candidate was
	// re-scored with llm.ScoreRelevanceSimple; NoMatchFallbackCount is how
	// many scored above zero.
	NoMatchFallback      bool `json:"no_match_fallback,omitempty"`
	NoMatchFallbackCount int  `json:"no_match_fallback_count,omitempty"`

	Downweight *DownweightTrace `json:"downweight,omitempty"`

	// PreExpansion is the fused, down-weighted ranking before temporal
	// expansion.
	PreExpansion RankedTrace     `json:"pre_expansion"`
	Expansion    *ExpansionTrace `json:"expansion,omitempty"`

	// DroppedByWindow and DroppedByMeta are the facts the exact time-window
	// and metadata filters removed, in ranked order.
	DroppedByWindow *IDListTrace `json:"dropped_by_window,omitempty"`
	DroppedByMeta   *IDListTrace `json:"dropped_by_meta,omitempty"`
	// DroppedByScope is what the exact project-scope filter removed
	// (RecallExperiment.Scope).
	DroppedByScope *IDListTrace `json:"dropped_by_scope,omitempty"`

	// Final is the ranking after every filter, best first. Cut is where
	// maxFacts cuts it: Final.Items[:Cut] (when the list is that long) are
	// the facts returned when there is no token budget. Returned lists the
	// fact IDs Recall actually returned, in order.
	Final    RankedTrace    `json:"final"`
	Cut      int            `json:"cut"`
	Returned []types.FactID `json:"returned"`
}

// KeywordTrace records one keyword-index query.
type KeywordTrace struct {
	// Tokens are the query tokens left after stopword filtering; Match is
	// the FTS5 MATCH expression built from them and sent to the store, and
	// Limit the row limit it was sent with.
	Tokens []string `json:"tokens"`
	// DroppedTokens are the tokens a RecallExperiment's filters removed
	// (Tokens are then what is left).
	DroppedTokens []string `json:"dropped_tokens,omitempty"`
	Match         string   `json:"match"`
	Limit         int      `json:"limit"`
	// Error is the store error, if any; the index then returns no hits.
	Error string `json:"error,omitempty"`
	// Total is the number of hits; Hits holds the first TopK, best first.
	Total int               `json:"total"`
	Hits  []KeywordTraceHit `json:"hits,omitempty"`
	// Depth is how many hits RecallExperiment.WeightedPool read before it
	// cut the pool (0 when it did not apply); Total and Hits then describe
	// the pool it kept.
	Depth int `json:"depth,omitempty"`
}

// keepPool narrows kt, which recorded the deepest read of a weighted pool,
// to the hits kept in pool, and records the depth read.
func (kt *KeywordTrace) keepPool(pool []types.ScoredFact, depth int) {
	in := make(map[types.FactID]bool, len(pool))
	for _, sf := range pool {
		in[sf.FactID] = true
	}
	hits := kt.Hits[:0]
	for _, h := range kt.Hits {
		if in[h.ID] {
			hits = append(hits, h)
		}
	}
	kt.Hits, kt.Total, kt.Depth = hits, len(pool), depth
}

// KeywordTraceHit is one keyword-index hit and how its score was derived.
type KeywordTraceHit struct {
	ID types.FactID `json:"id"`
	// BM25 is FTS5's raw score (lower is better). Normalized is -BM25
	// divided by the best hit's -BM25, before the 0.002 clamp and the
	// user boost; Clamped reports the clamp applied.
	BM25        float64 `json:"bm25"`
	Normalized  float64 `json:"normalized"`
	Clamped     bool    `json:"clamped,omitempty"`
	UserBoosted bool    `json:"user_boosted,omitempty"`
	Score       float64 `json:"score"`
}

// IndexTrace is one index's ranking: Total candidates, the first TopK of
// them best first.
type IndexTrace struct {
	Total int        `json:"total"`
	Items []ScoredID `json:"items,omitempty"`
}

// ScoredID is a fact and a score.
type ScoredID struct {
	ID    types.FactID `json:"id"`
	Score float64      `json:"score"`
}

// RankedTrace is a ranking: Total facts, the first TopK best first.
type RankedTrace struct {
	Total int        `json:"total"`
	Items []ScoredID `json:"items,omitempty"`
}

// IDListTrace is a set of facts: Total, and the first TopK IDs.
type IDListTrace struct {
	Total int            `json:"total"`
	IDs   []types.FactID `json:"ids,omitempty"`
}

// DownweightTrace records read-time down-weighting. PoolSize is how many
// candidates were weighed; Changed lists those whose weight was not 1, by
// fact ID (ChangedTotal counts them all).
type DownweightTrace struct {
	PoolSize     int                `json:"pool_size"`
	Error        string             `json:"error,omitempty"`
	ChangedTotal int                `json:"changed_total"`
	Changed      []DownweightedFact `json:"changed,omitempty"`
}

// DownweightedFact is one fact whose score the down-weighter changed.
type DownweightedFact struct {
	ID     types.FactID `json:"id"`
	Weight float64      `json:"weight"`
	Before float64      `json:"before"`
	After  float64      `json:"after"`
}

// ExpansionTrace records temporal expansion: the anchors (the top ranked
// facts with positive scores, at most 5) and every neighbour they pulled in,
// by fact ID.
type ExpansionTrace struct {
	Anchors         []ScoredID  `json:"anchors"`
	NeighboursTotal int         `json:"neighbours_total"`
	Neighbours      []Neighbour `json:"neighbours,omitempty"`
}

// Neighbour is one fact temporal expansion reached. Anchor is the
// highest-scoring anchor that reached it. AlreadyRanked neighbours keep
// their existing score; new ones are scored by Relevance
// (llm.ScoreRelevanceSimple), rescaled under rrf, giving Score. Missing
// reports a neighbour that could not be loaded and was not added.
type Neighbour struct {
	ID            types.FactID `json:"id"`
	Anchor        types.FactID `json:"anchor"`
	AlreadyRanked bool         `json:"already_ranked,omitempty"`
	Missing       bool         `json:"missing,omitempty"`
	Relevance     float64      `json:"relevance,omitempty"`
	Score         float64      `json:"score"`
}

func (t *RecallTrace) topK() int {
	if t.TopK > 0 {
		return t.TopK
	}
	return DefaultTraceTopK
}

// reset clears everything but TopK.
func (t *RecallTrace) reset() {
	*t = RecallTrace{TopK: t.TopK, TemporalPatternIndex: -1}
}

func traceRanked(list []ranked, k int) RankedTrace {
	rt := RankedTrace{Total: len(list)}
	n := min(len(list), k)
	if n > 0 {
		rt.Items = make([]ScoredID, n)
		for i := range n {
			rt.Items[i] = ScoredID{ID: list[i].factID, Score: list[i].score}
		}
	}
	return rt
}

// traceRankedIDs records an index's ranking from its ordered IDs and score
// map.
func traceRankedIDs(order []types.FactID, scores map[types.FactID]float64, k int) *IndexTrace {
	it := &IndexTrace{Total: len(order)}
	n := min(len(order), k)
	if n > 0 {
		it.Items = make([]ScoredID, n)
		for i := range n {
			it.Items[i] = ScoredID{ID: order[i], Score: scores[order[i]]}
		}
	}
	return it
}

// traceDropped returns the facts in before that are not in after, in
// before's order. after must be an order-preserving subsequence of before.
func traceDropped(before []types.FactID, after []ranked, k int) *IDListTrace {
	dl := &IDListTrace{}
	j := 0
	for _, id := range before {
		if j < len(after) && after[j].factID == id {
			j++
			continue
		}
		dl.Total++
		if len(dl.IDs) < k {
			dl.IDs = append(dl.IDs, id)
		}
	}
	return dl
}

func rankedIDs(list []ranked) []types.FactID {
	ids := make([]types.FactID, len(list))
	for i, r := range list {
		ids[i] = r.factID
	}
	return ids
}

func sortFactIDs(ids []types.FactID) {
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
}

// temporalPatternMatch mirrors classifyTemporalRegex, also returning the
// matching pattern's index (-1 when none matched).
func temporalPatternMatch(query string) (int, string) {
	return temporalPatternMatchWith(temporalPatterns, query)
}

// temporalPatternMatchWith is temporalPatternMatch over a given pattern list.
func temporalPatternMatchWith(patterns []*regexp.Regexp, query string) (int, string) {
	for i, p := range patterns {
		if m := p.FindString(query); m != "" {
			return i, p.String()
		}
	}
	return -1, ""
}
