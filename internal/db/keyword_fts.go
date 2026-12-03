package db

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// keywordIndexer is the subset of behavior MemoryDB needs from its keyword
// index. The only implementation is the FTS5-backed ftsKeywordIndex
// (persisted, trigger-maintained); the interface remains as the seam a test
// double can stand in on.
type keywordIndexer interface {
	Query(query string, limit int, w store.TimeWindow) []types.ScoredFact
	AllFactIDs() []types.FactID
	Add(fact types.Fact)
	Remove(factID types.FactID)
	BuildFrom(src index.FactSource) error
	IsBuilt() bool
	Len() int
}

// ftsKeywordIndex is a keywordIndexer backed by the store's SQLite FTS5 index
// (BM25 + porter). Unlike the in-memory KeywordIndex it replaces, it is
// persisted and maintained at write time by the facts_fts triggers — so it is
// always "built" (no rebuild-from-scan on process start / cache reload) and
// Add/Remove are no-ops (the triggers already handled the write).
type ftsKeywordIndex struct {
	store     *store.FactStore
	userBoost float64
	// provenance is RecallExperiment.UserBoostProvenance ("" in production).
	provenance string
	// roleWeights, when non-nil, replaces userBoost with one weight per
	// fact role (RecallExperiment.RolePrior); nil in production.
	roleWeights map[string]float64
	// roleScope, when non-nil, limits roleWeights to the facts it holds;
	// the rest take userBoost (RolePrior.ToolSessions). nil in production.
	roleScope map[types.FactID]bool
}

func newFTSKeywordIndex(s *store.FactStore, userBoost float64) *ftsKeywordIndex {
	return &ftsKeywordIndex{store: s, userBoost: userBoost}
}

// tracedKeywordQuerier is implemented by keyword indexes that can record a
// query into a KeywordTrace. It is discovered by type assertion so a test
// double need only implement keywordIndexer.
type tracedKeywordQuerier interface {
	queryTraced(query string, limit int, w store.TimeWindow, kt *KeywordTrace, topK int) []types.ScoredFact
}

// Query builds an FTS5 MATCH from the query's non-stopword tokens, runs it,
// and maps BM25 to a (0,1]-ish relevance score comparable to the temporal and
// embedding indexes so max-combination in Recall behaves. Mirrors the in-memory
// index's shape: top match ~1.0, others scaled down, [user] facts boosted.
//
// A non-zero window restricts the search to facts in it before the limit
// applies.
func (f *ftsKeywordIndex) Query(query string, limit int, w store.TimeWindow) []types.ScoredFact {
	return f.queryTraced(query, limit, w, nil, 0)
}

// queryTraced is Query, also recording into kt when it is non-nil (at most
// topK hits).
func (f *ftsKeywordIndex) queryTraced(query string, limit int, w store.TimeWindow, kt *KeywordTrace, topK int) []types.ScoredFact {
	return f.queryTokens(llm.FilterQueryTokens(query), limit, w, kt, topK)
}

// tokenKeywordQuerier is implemented by keyword indexes that can run a
// query from already-filtered tokens (RecallExperiment's token filters).
type tokenKeywordQuerier interface {
	queryTokens(tokens []string, limit int, w store.TimeWindow, kt *KeywordTrace, topK int) []types.ScoredFact
}

// quoteFTSToken double-quotes a term so FTS5 treats it as a bare string
// token, not a query-syntax keyword (AND/OR/NOT/NEAR) or operator char.
func quoteFTSToken(tok string) string {
	return `"` + strings.ReplaceAll(tok, `"`, `""`) + `"`
}

// queryTokens is queryTraced from the query's tokens.
func (f *ftsKeywordIndex) queryTokens(tokens []string, limit int, w store.TimeWindow, kt *KeywordTrace, topK int) []types.ScoredFact {
	if kt != nil {
		kt.Tokens = tokens
		kt.Limit = limit
	}
	if len(tokens) == 0 {
		return nil
	}
	quoted := make([]string, len(tokens))
	for i, tok := range tokens {
		quoted[i] = quoteFTSToken(tok)
	}
	match := strings.Join(quoted, " OR ")
	if kt != nil {
		kt.Match = match
	}

	hits, err := f.store.KeywordSearchIn(match, limit, w)
	if kt != nil {
		if err != nil {
			kt.Error = err.Error()
		}
		kt.Total = len(hits)
	}
	if err != nil || len(hits) == 0 {
		return nil
	}

	// BM25 is lower=better (unbounded-negative). Convert to positive
	// relevance and normalize by the best score in this result set so the
	// top hit lands near 1.0, matching the in-memory index's scale.
	bestRel := -hits[0].BM25 // hits are ORDER BY bm25 asc → hits[0] is best
	if bestRel <= 0 {
		bestRel = 1
	}
	out := make([]types.ScoredFact, 0, len(hits))
	for _, h := range hits {
		score := (-h.BM25) / bestRel
		normalized, clamped := score, false
		if score < 0.002 { // stay above the full-scan floor (0.001)
			score = 0.002
			clamped = true
		}
		boosted := f.isUser(h)
		if f.roleWeights != nil && (f.roleScope == nil || f.roleScope[h.ID]) {
			score *= roleWeight(f.roleWeights, factRole(h.Source, h.Content, f.provenance))
		} else if boosted {
			score *= f.userBoost
		}
		out = append(out, types.ScoredFact{FactID: h.ID, Score: score})
		if kt != nil && len(kt.Hits) < topK {
			kt.Hits = append(kt.Hits, KeywordTraceHit{
				ID: h.ID, BM25: h.BM25, Normalized: normalized,
				Clamped: clamped, UserBoosted: boosted, Score: score,
			})
		}
	}
	return out
}

// isUser mirrors the in-memory index's "[user]" boost: a fact counts as a user
// message if it's user-sourced or its content carries the "[user]" tag (the
// benchmark/hook formatting). A turn the harness injected (another agent's
// message, a notification) is not, even if an older capture stored it as
// user: those facts open with the injected framing. An experiment's
// provenance mode narrows it further (userBoosted).
func (f *ftsKeywordIndex) isUser(h store.KeywordHit) bool {
	return userBoosted(h.Source, h.Content, f.provenance)
}

// AllFactIDs returns every fact ID, used by the full-scan retrieval path to
// floor unmatched facts at a minimum score.
func (f *ftsKeywordIndex) AllFactIDs() []types.FactID {
	ids, err := f.store.AllIDs()
	if err != nil {
		return nil
	}
	return ids
}

// Add/Remove are no-ops: the facts_fts triggers maintain the index at write
// time. Present to satisfy keywordIndexer.
func (f *ftsKeywordIndex) Add(types.Fact)                   {}
func (f *ftsKeywordIndex) Remove(types.FactID)              {}
func (f *ftsKeywordIndex) BuildFrom(index.FactSource) error { return nil }

// IsBuilt is always true: the index is persisted and trigger-maintained, so it
// never needs the lazy rebuild-from-scan the in-memory index required.
func (f *ftsKeywordIndex) IsBuilt() bool { return true }

// Len returns the indexed fact count (== fact count, since every fact is
// indexed by the triggers).
func (f *ftsKeywordIndex) Len() int {
	n, err := f.store.Len()
	if err != nil {
		return 0
	}
	return n
}
