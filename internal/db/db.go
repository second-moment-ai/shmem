// Package db provides MemoryDB, a multi-index memory database coordinator.
package db

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/tokens"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Version is the MemoryDB format version.
const Version = "1.0.0"

// MemoryConfig holds configuration for MemoryDB.
type MemoryConfig struct {
	// Index toggles
	EnableKeywordIndex  bool `json:"enable_keyword_index"`
	EnableTemporalIndex bool `json:"enable_temporal_index"`

	// FullScanThreshold: below this fact count, retrieval scores the whole
	// keyword index directly rather than using the capped large-corpus path.
	FullScanThreshold int `json:"full_scan_threshold"`

	// Query settings
	DefaultMaxFacts  int    `json:"default_max_facts"`
	ScoreCombination string `json:"score_combination"` // "", "sum", "weighted", "rrf" ("max" is read as "")

	// Weights for weighted combination. SemanticWeight applies to the dense
	// embedding index. Under "rrf" these weight each index's rank
	// contribution instead of its raw score.
	KeywordWeight  float64 `json:"keyword_weight"`
	TemporalWeight float64 `json:"temporal_weight"`
	SemanticWeight float64 `json:"semantic_weight"`

	// RRFK is the rank-fusion damping constant: a fact's contribution from
	// one index is weight/(RRFK + rank). Larger values flatten the curve, so
	// being #1 in one index matters less and agreement across indexes
	// matters more. 60 is the value from the original RRF paper and the de
	// facto default in search engines. Only read when ScoreCombination is
	// "rrf"; 0 means use the default.
	RRFK int `json:"rrf_k"`
}

// scoreCombination resolves the fusion mode for one recall. An explicit
// non-max setting wins. Otherwise ("" or the legacy "max") it is "rrf" when
// the embedding index contributed a ranking and "max" when it did not.
//
// Both halves are measured (benchmarks/results/rrf_arms, LongMemEval session
// recall_all@5, n=150). With an embedder, max fusion threw the embedder away:
// OpenAI under max scored 83.3% against 90.0% under rrf, barely above
// keyword-only max at 81.3%, because BM25 and cosine scores are not on one
// scale and the larger one wins. Without one, rrf over keyword and temporal
// scored 79.3%, below max. So the switch keys on whether this query actually
// got embedding results, not on whether an embedder is configured: an
// embedder that fails to load degrades to the keyword baseline, not below it.
func scoreCombination(configured string, haveEmbedding bool) string {
	if configured != "" && configured != "max" {
		return configured
	}
	if haveEmbedding {
		return "rrf"
	}
	return "max"
}

// defaultRRFK is the damping constant from Cormack et al., "Reciprocal Rank
// Fusion outperforms Condorcet and individual Rank Learning Methods" (2009).
const defaultRRFK = 60

// floorScore keeps unmatched facts present but ranked last under score
// fusion, so a caller asking for more facts than any index matched still gets
// a full result rather than a short one.
const floorScore = 0.001

// minRRFWeight is the smallest index weight RRF will treat as meaningful when
// computing where the unmatched floor has to sit. Weights are configurable, so
// the floor is derived from this rather than from whatever the caller set.
const minRRFWeight = 0.1

// ranked is one fact and its fused score, ready for ordering.
type ranked struct {
	factID types.FactID
	score  float64
}

// sortRanked orders facts best-first, breaking ties by fact ID.
//
// The tie-break is load-bearing, not cosmetic: rankedList is built by ranging
// over a map, so its initial order is randomized per process, and full-scan
// puts every unmatched fact at an identical floor score. Without a total
// order, two runs over the same store return different facts at the budget
// boundary.
func sortRanked(list []ranked) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].factID < list[j].factID
	})
}

// indexWeight returns the configured weight for a named index, defaulting to
// 1.0 for an index with no explicit weight so that an unweighted setup fuses
// its inputs evenly.
func (db *MemoryDB) indexWeight(indexName string) float64 {
	switch indexName {
	case "keyword":
		if db.config.KeywordWeight > 0 {
			return db.config.KeywordWeight
		}
	case "temporal":
		if db.config.TemporalWeight > 0 {
			return db.config.TemporalWeight
		}
	case "embedding":
		if db.config.SemanticWeight > 0 {
			return db.config.SemanticWeight
		}
	}
	return 1.0
}

// DefaultMemoryConfig returns sensible defaults.
func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{
		EnableKeywordIndex:  true,
		EnableTemporalIndex: true,
		FullScanThreshold:   10000,
		DefaultMaxFacts:     50,
		ScoreCombination:    "", // automatic: see scoreCombination
		KeywordWeight:       0.4,
		TemporalWeight:      0.2,
		SemanticWeight:      0.4,
	}
}

// MemoryStats holds MemoryDB statistics.
type MemoryStats struct {
	FactCount          int                  `json:"fact_count"`
	SourceCounts       map[types.Source]int `json:"source_counts"`
	Inserts            int                  `json:"inserts"`
	Deletes            int                  `json:"deletes"`
	Recalls            int                  `json:"recalls"`
	KeywordIndexSize   int                  `json:"keyword_index_size"`
	TemporalIndexSize  int                  `json:"temporal_index_size"`
	EmbeddingIndexSize int                  `json:"embedding_index_size"`

	// A size of 0 is ambiguous on its own: the temporal index is built
	// lazily on first recall, so a fresh process reports 0 for an index
	// that is merely unbuilt, and both indexes report 0 when disabled.
	// Beta users read that as data loss. These let callers render the
	// difference. Deliberately not serialized — the JSON shape of this
	// struct is a stable surface and this is a presentation concern.
	TemporalIndexEnabled  bool `json:"-"`
	TemporalIndexBuilt    bool `json:"-"`
	EmbeddingIndexEnabled bool `json:"-"`
}

// MemoryDB coordinates FactStore and multiple indexes for multi-strategy retrieval.
type MemoryDB struct {
	path   string
	config MemoryConfig
	llm    llm.LLM

	Store          *store.FactStore
	keywordIndex   keywordIndexer
	temporalIndex  *index.TemporalIndex
	embeddingIndex *index.EmbeddingIndex

	mu    sync.RWMutex
	stats struct {
		Inserts int `json:"inserts"`
		Deletes int `json:"deletes"`
		Recalls int `json:"recalls"`
	}
}

// NewMemoryDB creates a new MemoryDB at the given path.
func NewMemoryDB(path string, l llm.LLM, config MemoryConfig) (*MemoryDB, error) {
	if l == nil {
		l = llm.NewMockLLM()
	}

	factStore, err := store.Open(filepath.Join(path, "facts"))
	if err != nil {
		return nil, fmt.Errorf("open fact store: %w", err)
	}

	db := &MemoryDB{
		path:   path,
		config: config,
		llm:    l,
		Store:  factStore,
	}

	if config.EnableKeywordIndex {
		// FTS5-backed (BM25 + porter): persisted and trigger-maintained, so
		// no rebuild-from-scan on open. userBoost=2.0 matches the in-memory
		// index it replaces.
		db.keywordIndex = newFTSKeywordIndex(factStore, 2.0)
	}
	if config.EnableTemporalIndex {
		db.temporalIndex = index.NewTemporalIndex()
	}

	// Embedding index is opt-in via SHMEM_EMBED_MODEL. Lazy-built like the
	// keyword/temporal indexes — no cost for write-only processes (hooks):
	// Insert only embeds once the index is built, and building happens on
	// first recall, so `shmem add` never loads a model. Measured at 200
	// inserts: 28.1ms with embedding off, 25.3ms with it on.
	//
	// The embedder is SHARED, owned by internal/llm, and must not be closed
	// here. MemoryDB is rebuilt per operation in long-running processes
	// (disk is ground truth), so a per-DB embedder would reload a ~123 MB
	// model every time and never release it.
	if embedder := llm.EmbedderFromEnv(); embedder != nil {
		// Persist vectors through the fact store so a reload loads them from
		// disk and embeds only new facts, instead of re-embedding the whole
		// corpus on every process start / cache reload.
		db.embeddingIndex = index.NewPersistentEmbeddingIndex(embedder, factStore)
		db.embeddingIndex.SetBuildLock(filepath.Join(path, "facts", "embed-build.lock"))
	}

	return db, nil
}

// Insert adds a new memory to the store and all indexes.
func (db *MemoryDB) Insert(content string, source types.Source, ts time.Time, metadata map[string]string) (types.FactID, error) {
	if ts.IsZero() {
		ts = time.Now()
	}
	if metadata == nil {
		metadata = make(map[string]string)
	}

	fact := types.Fact{
		ID:          types.NewFactID(),
		Content:     content,
		Source:      source,
		Timestamp:   ts,
		CallerUser:  metadata["caller_user"],
		CallerAgent: metadata["caller_agent"],
		Metadata:    metadata,
	}
	return db.InsertFact(fact)
}

// InsertFact inserts a fully-formed Fact, preserving fields like Project,
// Scope, OwnerUser, and SharedWith that are first-class columns in the
// unified-memory schema. Callers that need to set the project tag at write
// time (CLI add, hooks, importers) should use this directly.
//
// If Fact.ID is empty it's generated; if Timestamp is zero it's set to now.
// Insert is preserved as a thin wrapper for backward compatibility.
func (db *MemoryDB) InsertFact(fact types.Fact) (types.FactID, error) {
	// Enforce the server's fact-size cap at the local write too. Accepting
	// an oversized fact here would enqueue it for remote push in hosted
	// mode, where the server rejects it on every retry, forever.
	if err := types.CheckFactSize(fact.Content); err != nil {
		return "", err
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	if fact.ID == "" {
		fact.ID = types.NewFactID()
	}
	if fact.Timestamp.IsZero() {
		fact.Timestamp = time.Now()
	}
	if fact.Metadata == nil {
		fact.Metadata = make(map[string]string)
	}

	if err := db.Store.Add(fact); err != nil {
		return "", fmt.Errorf("store add: %w", err)
	}

	// Lazy indexes: only forward to the keyword/temporal indexes if they've
	// already been built in this process. If they haven't, SQLite remains the
	// source of truth — the next ensureIndexesBuilt() will pick up this fact
	// from the store. This is what makes db.Open() O(1) for write-only
	// processes (CLI hooks).
	if db.keywordIndex != nil && db.keywordIndex.IsBuilt() {
		db.keywordIndex.Add(fact)
	}
	if db.temporalIndex != nil && db.temporalIndex.IsBuilt() {
		db.temporalIndex.Add(fact)
	}
	if db.embeddingIndex != nil && db.embeddingIndex.IsBuilt() {
		db.embeddingIndex.Add(fact)
	}

	db.stats.Inserts++
	_ = db.Store.LogActivity("insert", fact.CallerUser, fact.CallerAgent)
	return fact.ID, nil
}

// InsertBatch adds multiple memories in a single SQLite transaction, then updates indexes.
//
// Items over types.MaxFactSize are skipped with a warning rather than
// failing the batch — bulk importers chunk thousands of facts per call,
// and one oversized record must not discard the rest. The returned IDs
// cover only the inserted facts.
func (db *MemoryDB) InsertBatch(items []types.Fact) ([]types.FactID, error) {
	kept := items[:0:0]
	for i := range items {
		if err := types.CheckFactSize(items[i].Content); err != nil {
			warn.Warnf("store", "skipped oversized fact in batch insert: %v", err)
			continue
		}
		kept = append(kept, items[i])
	}
	items = kept

	db.mu.Lock()
	defer db.mu.Unlock()

	// Assign IDs and fill defaults
	for i := range items {
		if items[i].ID == "" {
			items[i].ID = types.NewFactID()
		}
		if items[i].Timestamp.IsZero() {
			items[i].Timestamp = time.Now()
		}
		if items[i].Metadata == nil {
			items[i].Metadata = make(map[string]string)
		}
	}

	if err := db.Store.AddBatch(items); err != nil {
		return nil, fmt.Errorf("store add batch: %w", err)
	}

	// Hoist IsBuilt() checks out of the per-fact loop — the build state
	// can't change while we hold db.mu.
	kwBuilt := db.keywordIndex != nil && db.keywordIndex.IsBuilt()
	tmpBuilt := db.temporalIndex != nil && db.temporalIndex.IsBuilt()
	embBuilt := db.embeddingIndex != nil && db.embeddingIndex.IsBuilt()

	ids := make([]types.FactID, len(items))
	for i, fact := range items {
		ids[i] = fact.ID
		if kwBuilt {
			db.keywordIndex.Add(fact)
		}
		if tmpBuilt {
			db.temporalIndex.Add(fact)
		}
		if embBuilt {
			db.embeddingIndex.Add(fact)
		}
	}
	db.stats.Inserts += len(items)
	return ids, nil
}

// DeleteByProject removes all facts tagged with the given project from
// the store and all indexes. Returns the number of facts deleted.
//
// In the unified-memory model, "delete a project" means deleting every
// fact whose project tag matches — there's no per-project DB to remove.
// This iterates fact IDs and calls Delete one by one to keep indexes in
// sync (rather than running raw SQL and rebuilding indexes from scratch).
func (db *MemoryDB) DeleteByProject(project string) (int, error) {
	if project == "" {
		return 0, fmt.Errorf("DeleteByProject requires a non-empty project tag")
	}
	facts, err := db.Store.AllByFilter(store.FactFilter{Project: project})
	if err != nil {
		return 0, fmt.Errorf("list facts for project %q: %w", project, err)
	}
	deleted := 0
	for _, f := range facts {
		ok, err := db.Delete(f.ID)
		if err != nil {
			return deleted, fmt.Errorf("delete %s: %w", f.ID, err)
		}
		if ok {
			deleted++
		}
	}
	return deleted, nil
}

// DeleteBefore removes all facts with timestamp strictly before t, optionally
// scoped to a project. Returns the count deleted.
func (db *MemoryDB) DeleteBefore(before time.Time, project string) (int, error) {
	facts, err := db.Store.AllBefore(before, project)
	if err != nil {
		return 0, fmt.Errorf("list facts before %s: %w", before.Format(time.DateOnly), err)
	}
	deleted := 0
	for _, f := range facts {
		ok, err := db.Delete(f.ID)
		if err != nil {
			return deleted, fmt.Errorf("delete %s: %w", f.ID, err)
		}
		if ok {
			deleted++
		}
	}
	return deleted, nil
}

// RenameProject updates every fact tagged `from` to `to` in a single
// SQL statement. The keyword/temporal/semantic in-memory indexes are
// not project-aware so they need no update; just Save() afterward.
// Returns the number of rows affected.
func (db *MemoryDB) RenameProject(from, to string) (int, error) {
	if from == "" || to == "" {
		return 0, fmt.Errorf("RenameProject: both 'from' and 'to' must be non-empty")
	}
	if from == to {
		return 0, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.Store.RenameProject(from, to)
}

// Delete removes a memory from the store and all indexes.
func (db *MemoryDB) Delete(factID types.FactID) (bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	fact, err := db.Store.Get(factID)
	if err != nil {
		return false, err
	}
	if fact == nil {
		return false, nil
	}

	deleted, err := db.Store.Delete(factID)
	if err != nil {
		return false, err
	}
	if !deleted {
		return false, nil
	}

	// Lazy indexes: only forward removals if the index has been built.
	// An unbuilt index has nothing to remove; the next BuildFrom() will see
	// the already-deleted row missing from SQLite.
	if db.keywordIndex != nil && db.keywordIndex.IsBuilt() {
		db.keywordIndex.Remove(factID)
	}
	if db.temporalIndex != nil && db.temporalIndex.IsBuilt() {
		db.temporalIndex.Remove(factID)
	}
	if db.embeddingIndex != nil && db.embeddingIndex.IsBuilt() {
		db.embeddingIndex.Remove(factID)
	}

	db.stats.Deletes++
	return true, nil
}

// RecallOptions holds optional parameters for Recall.
type RecallOptions struct {
	Since  time.Time // only include facts after this time (zero = no lower bound)
	Before time.Time // only include facts before this time (zero = no upper bound)

	// Downweight, when non-nil, is a read-time relevance multiplier applied to
	// each candidate fact's combined score before ranking/truncation. It
	// returns a factor (1.0 = neutral, <1 = demote). This is where query-aware
	// relevance lives: the caller (the QA pipeline, which has the query
	// classifier) decides that, say, for a "synthesize about me" question,
	// captured tool outputs and past-answer echoes should rank below
	// substantive statements. db stays generic — it just applies the factor.
	//
	// When set, Recall also widens its index candidate pool (see CandidatePool)
	// so facts the raw keyword score buried can still be promoted by the
	// weighting; without that, re-scoring a tiny top-N pool can't recover a
	// substantive fact the index ranked at #200.
	Downweight func(types.Fact) float64

	// CandidatePool overrides the index candidate-pool size used when
	// Downweight is set (0 = a sensible default). Ignored when Downweight is
	// nil, so the default retrieval path — and the benchmark/LongMemEval
	// floor — is byte-for-byte unchanged.
	CandidatePool int
}

// defaultDownweightPool is the candidate pool queried from the keyword index
// when a Downweight function is active. Large enough that substantive facts
// buried below keyword-dense noise still enter the set to be promoted.
const defaultDownweightPool = 400

// windowCandidatePool is how many in-window candidates each index contributes
// to a time-filtered recall, when the caller's limit asks for fewer. Rank
// fusion rewards facts that rank moderately in several indexes, and a 20-deep
// list cuts those off: on LongMemEval's _s haystacks loaded into one ~200k-fact
// store, asking each question within a week of its gold sessions, the top 10
// held a gold session for 69.8% of questions with 20 per index, 72.2% with
// 200 and 72.6% with 1000 (72.4% before windows were applied in the indexes,
// when each index returned up to 1000 or every match). In-window candidates
// are cheap, so this takes the deep end.
const windowCandidatePool = 1000

// Recall queries all indexes and merges results.
func (db *MemoryDB) Recall(query string, maxFacts int, tokenBudget int, opts ...RecallOptions) (types.RecallResult, error) {
	// Hydrate the keyword/temporal indexes from SQLite on first use. Done
	// outside the main RLock because the build mutates index maps; the
	// sync.Once inside each index makes concurrent first-callers serialize on
	// the build (not on db.mu) and provides happens-before for subsequent
	// readers.
	if err := db.ensureIndexesBuilt(); err != nil {
		return types.RecallResult{Query: query}, err
	}

	db.mu.RLock()
	defer db.mu.RUnlock()

	if maxFacts <= 0 {
		maxFacts = db.config.DefaultMaxFacts
	}
	db.stats.Recalls++

	storeLen, err := db.Store.Len()
	if err != nil {
		return types.RecallResult{Query: query}, err
	}

	allResults := make(map[types.FactID]float64)
	indexContributions := make(map[string]map[types.FactID]float64)
	// Each index's own ordering, best first. Rank fusion needs positions
	// rather than scores, because the scores are not commensurable: keyword
	// relevance is normalized against the best hit in its own result set, so
	// its top hit is always exactly 1.0, while cosine similarity is an
	// absolute value in [0,1]. Combining those numerically lets the keyword
	// head dominate whatever the other indexes think.
	indexRankings := make(map[string][]types.FactID)

	var recallOpts RecallOptions
	if len(opts) > 0 {
		recallOpts = opts[0]
	}
	// A time window is applied inside each index, before its top-N cut, so
	// every index contributes its best in-window candidates. Cutting first
	// and filtering after would leave low-IDF queries (terms in nearly
	// every fact, tie-broken by fact ID) with no in-window candidates at
	// all. The exact filter further down still runs as the final word.
	window := store.TimeWindow{Since: recallOpts.Since, Before: recallOpts.Before}

	indexLimit := maxFacts * 2
	// A read-time down-weighter needs a wider candidate pool than the final
	// top-N: it demotes noise so buried substantive facts can rise, which only
	// works if those facts are in the pool to begin with.
	if recallOpts.Downweight != nil {
		pool := recallOpts.CandidatePool
		if pool <= 0 {
			pool = defaultDownweightPool
		}
		if pool > indexLimit {
			indexLimit = pool
		}
	}

	fullScan := storeLen < db.config.FullScanThreshold

	// Per-index candidate limit. Full scan asks each index for the whole
	// store so the ranking covers everything; above the threshold each index
	// contributes a bounded candidate pool.
	perIndexLimit := indexLimit
	if !window.IsZero() && perIndexLimit < windowCandidatePool {
		perIndexLimit = windowCandidatePool
	}
	if fullScan {
		perIndexLimit = storeLen
	}

	// Every enabled index is consulted in BOTH modes. It used to be only the
	// keyword index below FullScanThreshold, which silently made the opt-in
	// embedding index dead code for any store under 10k facts — i.e. for
	// almost every real store, and for every question in the benchmark.
	var fallbackScored bool
	if db.keywordIndex != nil {
		kwResults := db.keywordIndex.Query(query, perIndexLimit, window)
		if len(kwResults) > 0 {
			contrib := make(map[types.FactID]float64, len(kwResults))
			order := make([]types.FactID, 0, len(kwResults))
			for _, sf := range kwResults {
				contrib[sf.FactID] = sf.Score
				order = append(order, sf.FactID)
			}
			indexContributions["keyword"] = contrib
			indexRankings["keyword"] = order
		}
	} else if fullScan {
		// No keyword index: score every fact directly. This is the only path
		// that needs Store.All(), so it stays inside the full-scan case.
		allFacts, err := db.Store.All()
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		for _, f := range allFacts {
			score := llm.ScoreRelevanceSimple(query, f.Content)
			if score < floorScore {
				score = floorScore
			}
			allResults[f.ID] = score
		}
		fallbackScored = true
	}

	// The temporal index contributes candidates only above the full-scan
	// threshold, as it always has. Adding it to the full-scan path was tried
	// and measured: it ranks by recency, which is close to orthogonal to
	// relevance here, and cost ~2 points of session recall@5 on LongMemEval.
	// Below the threshold it still does its real job further down — temporal
	// EXPANSION around the top anchors — which is a different mechanism.
	if !fullScan && db.temporalIndex != nil && classifyTemporalRegex(query) != "" {
		tempResults := db.temporalIndex.QueryWindow(perIndexLimit, window.Since, window.Before)
		if len(tempResults) > 0 {
			contrib := make(map[types.FactID]float64, len(tempResults))
			order := make([]types.FactID, 0, len(tempResults))
			for _, sf := range tempResults {
				contrib[sf.FactID] = sf.Score
				order = append(order, sf.FactID)
			}
			indexContributions["temporal"] = contrib
			indexRankings["temporal"] = order
		}
	}

	if db.embeddingIndex != nil {
		var keep func(types.FactID, int64) bool
		if !window.IsZero() {
			keep, err = db.embeddingWindow(window)
			if err != nil {
				return types.RecallResult{Query: query}, err
			}
		}
		embResults := db.embeddingIndex.QueryWhere(query, perIndexLimit, keep)
		if len(embResults) > 0 {
			contrib := make(map[types.FactID]float64, len(embResults))
			order := make([]types.FactID, 0, len(embResults))
			for _, sf := range embResults {
				contrib[sf.FactID] = sf.Score
				order = append(order, sf.FactID)
			}
			indexContributions["embedding"] = contrib
			indexRankings["embedding"] = order
		}
	}

	// Combine scores from different indexes.
	//
	// "rrf" fuses RANKS, everything else fuses scores. Rank fusion is the
	// scale-free option: a fact scores sum(weight / (k + rank)) over the
	// indexes that returned it, so an index cannot win by having a larger
	// numeric range than its peers, and facts several indexes agree on rise
	// above facts any one index loves.
	//
	// Without a keyword index the fallback above has already seeded raw
	// 0..1 scores, and rank terms (at most ~1/61) added on top would leave
	// the embedding ranking nearly inert, so that path stays on max.
	combination := scoreCombination(db.config.ScoreCombination, len(indexRankings["embedding"]) > 0 && !fallbackScored)
	if combination == "rrf" {
		rrfK := db.config.RRFK
		if rrfK <= 0 {
			rrfK = defaultRRFK
		}
		for indexName, order := range indexRankings {
			weight := db.indexWeight(indexName)
			for rank, factID := range order {
				allResults[factID] += weight / float64(rrfK+rank+1)
			}
		}
	} else {
		for indexName, results := range indexContributions {
			for factID, score := range results {
				switch combination {
				case "max":
					if existing, ok := allResults[factID]; !ok || score > existing {
						allResults[factID] = score
					}
				case "sum":
					allResults[factID] += score
				case "weighted":
					allResults[factID] += score * db.indexWeight(indexName)
				default:
					// Default to max
					if existing, ok := allResults[factID]; !ok || score > existing {
						allResults[factID] = score
					}
				}
			}
		}
	}

	// Full scan guarantees a ranking over the whole store, so facts that no
	// index matched still have to appear — below everything that did. The
	// floor has to sit under the smallest score any fusion scheme can
	// produce, which for RRF is weight/(k+storeLen) and shrinks as the store
	// grows; a fixed 0.001 would outrank genuine matches in a large store.
	if fullScan && !fallbackScored && db.keywordIndex != nil {
		floor := floorScore
		if combination == "rrf" {
			rrfK := db.config.RRFK
			if rrfK <= 0 {
				rrfK = defaultRRFK
			}
			floor = minRRFWeight / float64(rrfK+storeLen+1) / 2
		}
		for _, fid := range db.keywordIndex.AllFactIDs() {
			if _, exists := allResults[fid]; !exists {
				allResults[fid] = floor
			}
		}
	}

	// Fallback: if no results but store has facts, try keyword scoring
	if len(allResults) == 0 && storeLen > 0 {
		allFacts, err := db.Store.All()
		if err == nil {
			for _, f := range allFacts {
				score := llm.ScoreRelevanceSimple(query, f.Content)
				if score > 0 {
					allResults[f.ID] = score
				}
			}
		}
	}

	// Read-time query-aware down-weighting: multiply each candidate's combined
	// score by the caller-supplied factor before ranking, so demoted classes
	// (e.g. captured tool outputs / past-answer echoes for a synthesis query)
	// fall below substantive facts and don't survive the top-N truncation.
	// Requires the candidate's content, so materialize the pool once here.
	if recallOpts.Downweight != nil && len(allResults) > 0 {
		ids := make([]types.FactID, 0, len(allResults))
		for fid := range allResults {
			ids = append(ids, fid)
		}
		if cands, err := db.Store.GetMany(ids); err == nil {
			for i := range cands {
				w := recallOpts.Downweight(cands[i])
				if w != 1.0 {
					allResults[cands[i].ID] *= w
				}
			}
		}
	}

	// Sort by combined score
	rankedList := make([]ranked, 0, len(allResults))
	for fid, score := range allResults {
		rankedList = append(rankedList, ranked{fid, score})
	}
	sortRanked(rankedList)

	// Temporal expansion
	temporalHint := classifyTemporalRegex(query)
	if temporalHint != "" && db.temporalIndex != nil && len(rankedList) > 0 {
		// Get top 5 anchors with positive scores
		var anchors []types.FactID
		for i, r := range rankedList {
			if i >= 5 || r.score <= 0 {
				break
			}
			anchors = append(anchors, r.factID)
		}
		if len(anchors) > 0 {
			// Each neighbour remembers the best anchor that pulled it in.
			expandedIDs := make(map[types.FactID]float64)
			for i, anchorID := range anchors {
				contextIDs := db.temporalIndex.GetContext(anchorID, 5)
				for _, cid := range contextIDs {
					if rankedList[i].score > expandedIDs[cid] {
						expandedIDs[cid] = rankedList[i].score
					}
				}
			}

			// Preserve original scores, only score newly expanded facts
			originalScores := make(map[types.FactID]float64, len(rankedList))
			for _, r := range rankedList {
				originalScores[r.factID] = r.score
			}
			for fid, anchorScore := range expandedIDs {
				if _, exists := originalScores[fid]; !exists {
					fact, err := db.Store.Get(fid)
					if err == nil && fact != nil {
						relevance := llm.ScoreRelevanceSimple(query, fact.Content)
						if combination == "rrf" {
							// Fused scores top out near 1/61, so a raw 0..1
							// relevance would put loosely related neighbours
							// above every real hit. Keep them on the fused
							// scale: below their anchor, ordered by relevance.
							relevance = anchorScore * 0.99 * (0.5 + 0.5*relevance)
						}
						originalScores[fid] = relevance
					}
				}
			}

			// Re-rank
			rankedList = rankedList[:0]
			for fid, score := range originalScores {
				rankedList = append(rankedList, ranked{fid, score})
			}
			sortRanked(rankedList)
		}
	}

	// Exact time filter. The indexes already applied the window, but at
	// millisecond resolution, and temporal expansion and the full-scan floor
	// add facts from outside it.
	if !window.IsZero() {
		ids := make([]types.FactID, len(rankedList))
		for i, r := range rankedList {
			ids[i] = r.factID
		}
		stamps, err := db.timestampsOf(ids)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		filtered := rankedList[:0]
		for _, r := range rankedList {
			if ts, ok := stamps[r.factID]; ok && window.Contains(ts) {
				filtered = append(filtered, r)
			}
		}
		rankedList = filtered
	}

	// Select facts by token budget or max_facts
	var facts []types.Fact
	var tokensUsed int

	if tokenBudget > 0 {
		// Token-budgeted selection using greedy packing.
		//
		// maxFacts is an upper bound, not a hint the budget may override.
		// This branch used to hand PackByBudget every candidate and never
		// apply maxFacts, so the cap was silently dropped whenever a token
		// budget was set — and mcpserver's recall_memory sets one by default
		// (DefaultMaxResultTokens). A user with a 318,000-fact store asked
		// for max_facts=5 and got 140 facts filling the whole budget.
		//
		// Capping the candidate pool first (rankedList is score-ordered) and
		// packing within it keeps both constraints: never more than maxFacts,
		// never more than tokenBudget, still the highest-scoring facts.
		type candidate struct {
			fact  types.Fact
			score float64
		}
		pool := rankedList
		if maxFacts > 0 && len(pool) > maxFacts {
			pool = pool[:maxFacts]
		}
		candidates := make([]candidate, 0, len(pool))
		for _, r := range pool {
			f, err := db.Store.Get(r.factID)
			if err == nil && f != nil {
				candidates = append(candidates, candidate{*f, r.score})
			}
		}

		selected, used := tokens.PackByBudget(
			candidates,
			tokenBudget,
			func(c candidate) int { return c.fact.TokenCount() },
			func(c candidate) float64 { return c.score },
			"greedy",
		)
		for _, s := range selected {
			facts = append(facts, s.fact)
		}
		tokensUsed = used
	} else {
		// Traditional max_facts selection
		var topIDs []types.FactID
		for i, r := range rankedList {
			if i >= maxFacts {
				break
			}
			topIDs = append(topIDs, r.factID)
		}
		facts, err = db.Store.GetMany(topIDs)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		for _, f := range facts {
			tokensUsed += f.TokenCount()
		}
	}

	return types.RecallResult{
		Query:       query,
		Facts:       facts,
		LLMCalls:    0,
		TokenBudget: tokenBudget,
		TokensUsed:  tokensUsed,
	}, nil
}

// Get retrieves a fact by ID.
func (db *MemoryDB) Get(factID types.FactID) (*types.Fact, error) {
	return db.Store.Get(factID)
}

// Save persists the database to disk.
func (db *MemoryDB) Save() error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if err := os.MkdirAll(db.path, 0700); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}

	// Save config and stats
	dbMeta := map[string]any{
		"version": Version,
		"config": map[string]any{
			"enable_keyword_index":  db.config.EnableKeywordIndex,
			"enable_temporal_index": db.config.EnableTemporalIndex,
			"full_scan_threshold":   db.config.FullScanThreshold,
			"default_max_facts":     db.config.DefaultMaxFacts,
			"score_combination":     db.config.ScoreCombination,
		},
		"stats": map[string]int{
			"inserts": db.stats.Inserts,
			"deletes": db.stats.Deletes,
			"recalls": db.stats.Recalls,
		},
		"saved_at": time.Now().Format(time.RFC3339Nano),
	}

	data, err := json.MarshalIndent(dbMeta, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal db.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(db.path, "db.json"), data, 0600); err != nil {
		return fmt.Errorf("write db.json: %w", err)
	}

	return nil
}

// Load loads a MemoryDB from disk.
func Load(path string, l llm.LLM) (*MemoryDB, error) {
	if l == nil {
		l = llm.NewMockLLM()
	}

	config := DefaultMemoryConfig()
	statsInserts, statsDeletes, statsRecalls := 0, 0, 0

	dbJSONPath := filepath.Join(path, "db.json")
	if data, err := os.ReadFile(dbJSONPath); err == nil {
		var meta map[string]any
		if err := json.Unmarshal(data, &meta); err == nil {
			if cfg, ok := meta["config"].(map[string]any); ok {
				if v, ok := cfg["enable_keyword_index"].(bool); ok {
					config.EnableKeywordIndex = v
				}
				if v, ok := cfg["enable_temporal_index"].(bool); ok {
					config.EnableTemporalIndex = v
				}
				if v, ok := cfg["full_scan_threshold"].(float64); ok {
					config.FullScanThreshold = int(v)
				}
				if v, ok := cfg["default_max_facts"].(float64); ok {
					config.DefaultMaxFacts = int(v)
				}
				// "max" was the default and Save wrote it into every
				// db.json, so a stored "max" is indistinguishable from
				// "never chosen". Read it as automatic.
				if v, ok := cfg["score_combination"].(string); ok && v != "max" {
					config.ScoreCombination = v
				}
			}
			if stats, ok := meta["stats"].(map[string]any); ok {
				if v, ok := stats["inserts"].(float64); ok {
					statsInserts = int(v)
				}
				if v, ok := stats["deletes"].(float64); ok {
					statsDeletes = int(v)
				}
				if v, ok := stats["recalls"].(float64); ok {
					statsRecalls = int(v)
				}
			}
		}
	}

	db, err := NewMemoryDB(path, l, config)
	if err != nil {
		return nil, err
	}
	db.stats.Inserts = statsInserts
	db.stats.Deletes = statsDeletes
	db.stats.Recalls = statsRecalls

	// The keyword index is persisted in SQLite (FTS5) and maintained at write
	// time, so it needs no build here. The temporal (and opt-in embedding)
	// indexes are built lazily on the first Recall in this process
	// (ensureIndexesBuilt). This makes Load O(1) wrt fact count — `shmem add`
	// from hooks no longer pays a rebuild tax. SQLite remains ground truth, so
	// a later build sees every fact written between Open and the first read.

	return db, nil
}

// embeddingWindow returns the embedding index's filter for facts timestamped
// within w. With rowids it is a bitmap read from fact_times's index, which
// costs a bit per fact in the store and reads no fact pages; otherwise it
// matches fact ids. Both are exact only to the millisecond, so callers still
// apply the exact filter.
func (db *MemoryDB) embeddingWindow(w store.TimeWindow) (func(types.FactID, int64) bool, error) {
	if db.embeddingIndex.HasRowIDs() {
		rids, err := db.Store.RowIDsInWindow(w)
		if err != nil {
			return nil, err
		}
		var bits []uint64
		for _, r := range rids {
			if r < 0 {
				continue
			}
			for int(r>>6) >= len(bits) {
				bits = append(bits, 0)
			}
			bits[r>>6] |= 1 << (r & 63)
		}
		return func(_ types.FactID, r int64) bool {
			return r >= 0 && int(r>>6) < len(bits) && bits[r>>6]&(1<<(r&63)) != 0
		}, nil
	}
	ids, err := db.Store.IDsInWindow(w)
	if err != nil {
		return nil, err
	}
	set := make(map[types.FactID]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return func(id types.FactID, _ int64) bool {
		_, ok := set[id]
		return ok
	}, nil
}

// timestampsOf returns the timestamp of each id that exists. The temporal
// index already holds every fact's timestamp in memory once built; ids it
// does not know (or every id, when it is disabled) are read from SQLite
// without their content. Deleted facts are absent from the result.
func (db *MemoryDB) timestampsOf(ids []types.FactID) (map[types.FactID]time.Time, error) {
	out := make(map[types.FactID]time.Time, len(ids))
	missing := ids
	if db.temporalIndex != nil && db.temporalIndex.IsBuilt() {
		missing = nil
		for _, id := range ids {
			if ts, ok := db.temporalIndex.Timestamp(id); ok {
				out[id] = ts
			} else {
				missing = append(missing, id)
			}
		}
	}
	if len(missing) > 0 {
		stored, err := db.Store.Timestamps(missing)
		if err != nil {
			return nil, err
		}
		for id, ts := range stored {
			out[id] = ts
		}
	}
	return out, nil
}

// ensureIndexesBuilt hydrates the keyword and temporal indexes from SQLite if
// they have not yet been built in this process. Cheap (atomic check + already-
// run sync.Once) on the hot path; the first call pays the historical rebuild
// cost.
//
// Concurrency: the build runs under db.mu.Lock so no concurrent Insert can
// commit a write to SQLite between the index's Store.All() snapshot and the
// `built = true` flip. Without that exclusion, a fact written during the
// build window would be in SQLite but missing from the index until process
// restart. The per-index sync.Once still serializes simultaneous first-
// callers; this method only needs to do real work once per process.
func (db *MemoryDB) ensureIndexesBuilt() error {
	needsBuild := false
	if db.keywordIndex != nil && !db.keywordIndex.IsBuilt() {
		needsBuild = true
	}
	if db.temporalIndex != nil && !db.temporalIndex.IsBuilt() {
		needsBuild = true
	}
	if db.embeddingIndex != nil && !db.embeddingIndex.IsBuilt() {
		needsBuild = true
	}
	if !needsBuild {
		return nil
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	if db.keywordIndex != nil && !db.keywordIndex.IsBuilt() {
		if err := db.keywordIndex.BuildFrom(db.Store); err != nil {
			return fmt.Errorf("build keyword index: %w", err)
		}
	}
	if db.temporalIndex != nil && !db.temporalIndex.IsBuilt() {
		if err := db.temporalIndex.BuildFrom(db.Store); err != nil {
			return fmt.Errorf("build temporal index: %w", err)
		}
	}
	if db.embeddingIndex != nil && !db.embeddingIndex.IsBuilt() {
		if err := db.embeddingIndex.BuildFrom(db.Store); err != nil {
			return fmt.Errorf("build embedding index: %w", err)
		}
	}
	return nil
}

// Open opens or creates a MemoryDB at the given path.
func Open(path string, l llm.LLM, config *MemoryConfig) (*MemoryDB, error) {
	// Check if existing DB
	dbJSON := filepath.Join(path, "db.json")
	factsDir := filepath.Join(path, "facts")
	if fileExists(dbJSON) || dirExists(factsDir) {
		return Load(path, l)
	}

	cfg := DefaultMemoryConfig()
	if config != nil {
		cfg = *config
	}
	return NewMemoryDB(path, l, cfg)
}

// Stats returns memory statistics.
func (db *MemoryDB) Stats() (MemoryStats, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()

	sourceCounts, err := db.Store.Stats("")
	if err != nil {
		return MemoryStats{}, err
	}

	storeLen, err := db.Store.Len()
	if err != nil {
		return MemoryStats{}, err
	}

	ms := MemoryStats{
		FactCount:    storeLen,
		SourceCounts: sourceCounts,
		Inserts:      db.stats.Inserts,
		Deletes:      db.stats.Deletes,
		Recalls:      db.stats.Recalls,
	}
	if db.keywordIndex != nil {
		ms.KeywordIndexSize = db.keywordIndex.Len()
	}
	if db.temporalIndex != nil {
		ms.TemporalIndexEnabled = true
		ms.TemporalIndexBuilt = db.temporalIndex.IsBuilt()
		ms.TemporalIndexSize = db.temporalIndex.Len()
	}
	if db.embeddingIndex != nil {
		ms.EmbeddingIndexEnabled = true
		ms.EmbeddingIndexSize = db.embeddingIndex.Len()
	}
	return ms, nil
}

// Len returns the number of facts in the store.
func (db *MemoryDB) Len() (int, error) {
	return db.Store.Len()
}

// Close closes the underlying store.
func (db *MemoryDB) Close() error {
	return db.Store.Close()
}

// Path returns the database directory path.
func (db *MemoryDB) Path() string {
	return db.path
}

// --- Temporal classification ---

// temporalPatterns matches queries with temporal intent.
var temporalPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bwhen did\b`),
	regexp.MustCompile(`(?i)\bwhat date\b`),
	regexp.MustCompile(`(?i)\bwhat day\b`),
	regexp.MustCompile(`(?i)\bwhat time\b`),
	regexp.MustCompile(`(?i)\bhow long ago\b`),
	regexp.MustCompile(`(?i)\bhow many (?:days|weeks|months)\b`),
	regexp.MustCompile(`(?i)\b(?:before|after) did\b`),
	regexp.MustCompile(`(?i)\bfirst time\b`),
	regexp.MustCompile(`(?i)\blast time\b`),
	regexp.MustCompile(`(?i)\bearliest\b`),
	regexp.MustCompile(`(?i)\bmost recent\b`),
	regexp.MustCompile(`(?i)\bwhat order\b`),
	regexp.MustCompile(`(?i)\bchronological\b`),
	regexp.MustCompile(`(?i)\byesterday\b`),
	regexp.MustCompile(`(?i)\blast\s+(?:week|month|year|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b`),
	regexp.MustCompile(`(?i)\b(?:before|after|since)\b`),
	regexp.MustCompile(`(?i)\bago\b`),
}

// classifyTemporalRegex returns the matched temporal phrase or "" if not temporal.
func classifyTemporalRegex(query string) string {
	for _, p := range temporalPatterns {
		if m := p.FindString(query); m != "" {
			return strings.ToLower(m)
		}
	}
	return ""
}

// --- Helpers ---

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
