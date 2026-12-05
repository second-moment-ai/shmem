// Package db provides MemoryDB, a multi-index memory database coordinator.
package db

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
		SemanticWeight:      semanticWeightFromEnv(),
	}
}

// DefaultSemanticWeight is the embedding index's rank-fusion weight for
// local potion embeddings (the default embedder), against the keyword
// index's 0.4. In a retrieval study over labelled questions on coding-agent
// stores, with potion-retrieval-32M, 0.2 gave the best essential-fact
// recall and 0.4 scored 2.9 points lower. The weight was tuned on one
// store; SHMEM_EMBED_WEIGHT overrides it, so a replay can check it on
// others.
const DefaultSemanticWeight = 0.2

// ConfiguredSemanticWeight is the weight for an embedder other than potion
// (ollama, openai). The study measured potion only, so those keep the
// weight they had before potion became the default.
const ConfiguredSemanticWeight = 0.4

// semanticWeightFromEnv returns SHMEM_EMBED_WEIGHT when it is a positive
// number, else the default for the configured embedder.
func semanticWeightFromEnv() float64 {
	def := DefaultSemanticWeight
	if cfg := llm.EmbedConfigFromEnv(); !cfg.Off && !strings.EqualFold(cfg.Provider, llm.DefaultEmbedProvider) {
		def = ConfiguredSemanticWeight
	}
	if v := strings.TrimSpace(os.Getenv("SHMEM_EMBED_WEIGHT")); v != "" {
		if w, err := strconv.ParseFloat(v, 64); err == nil && w > 0 && !math.IsInf(w, 0) {
			return w
		}
		warn.Warnf("config", "SHMEM_EMBED_WEIGHT=%q is not a positive number; using %g", v, def)
	}
	return def
}

// RecallEmbedBudget bounds how long one recall spends embedding facts that
// have no vector yet (see index.EmbeddingIndex.SetPassBudget). A store with
// a large backlog is embedded over several recalls, or at once by
// BackfillEmbeddings (`shmem admin embed`), rather than stalling one read.
// Local potion embeds roughly 13,000 facts a second, so this is several
// thousand facts per recall. A variable so benchmarks, which need every fact
// embedded before they measure, can set it to 0 (no bound).
var RecallEmbedBudget = 500 * time.Millisecond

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

	// A size of 0 is ambiguous on its own: an index reports 0 when it is
	// disabled as well as when it is empty. Beta users read that as data
	// loss. These let callers render the difference. (The temporal index
	// now lives in SQLite and is always built; TemporalIndexBuilt stays for
	// callers that check it.) Deliberately not serialized — the JSON shape of this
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
	embeddingIndex *index.EmbeddingIndex

	mu sync.RWMutex
	// dfCache memoizes keyword document frequencies for
	// RecallExperiment.DropCommonFraction.
	dfCache docFreqCache
	stats   struct {
		Inserts int `json:"inserts"`
		Deletes int `json:"deletes"`
		// Recall runs under the read lock, so concurrent recalls bump
		// this counter together.
		Recalls atomic.Int64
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

	// Embedding index: on by default (local potion), configured or turned
	// off by SHMEM_EMBED_MODEL (see llm.EmbedConfigFromEnv). Lazy-built — no
	// cost for write-only processes (hooks): Insert only embeds once the
	// index is built, and building happens on first recall, so `shmem add`
	// never loads a model. Measured at 200 inserts: 28.1ms with embedding
	// off, 25.3ms with it on. A recall embeds the backlog for at most
	// RecallEmbedBudget, and a model that is still downloading leaves recall
	// keyword-only until it arrives.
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
		db.embeddingIndex.SetPassBudget(RecallEmbedBudget)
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

	// Lazy indexes: only forward to the in-process indexes if they've
	// already been built in this process. If they haven't, SQLite remains the
	// source of truth — the next ensureIndexesBuilt() will pick up this fact
	// from the store. This is what makes db.Open() O(1) for write-only
	// processes (CLI hooks).
	if db.keywordIndex != nil && db.keywordIndex.IsBuilt() {
		db.keywordIndex.Add(fact)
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
	embBuilt := db.embeddingIndex != nil && db.embeddingIndex.IsBuilt()

	ids := make([]types.FactID, len(items))
	for i, fact := range items {
		ids[i] = fact.ID
		if kwBuilt {
			db.keywordIndex.Add(fact)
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

	// Meta restricts recall to facts whose metadata matches it (nil = no
	// restriction). Like the time window it is applied inside each index,
	// before its top-N cut, and again exactly on the final list.
	Meta types.MetaFilter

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

	// Trace, when non-nil, is filled with a record of what this recall did
	// (see RecallTrace). It does not change the result.
	Trace *RecallTrace

	// Experiment selects opt-in variants for measurement; nil is
	// production behaviour. See RecallExperiment.
	Experiment *RecallExperiment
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
	// Hydrate the in-process indexes from SQLite on first use. Done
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
	db.stats.Recalls.Add(1)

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
	tr := recallOpts.Trace
	var topK int
	if tr != nil {
		tr.reset()
		topK = tr.topK()
		tr.Query = query
		tr.MaxFacts = maxFacts
		tr.TokenBudget = tokenBudget
		tr.StoreLen = storeLen
		tr.FullScanThreshold = db.config.FullScanThreshold
		tr.Since = recallOpts.Since
		tr.Before = recallOpts.Before
		tr.MetaFilter = !recallOpts.Meta.IsZero()
		tr.DownweightSet = recallOpts.Downweight != nil
		tr.CandidatePool = recallOpts.CandidatePool
		tr.TemporalHint = recallOpts.Experiment.temporalHint(query)
		if x := recallOpts.Experiment; x != nil && x.TemporalOverride {
			tr.TemporalPatternIndex = -1
		} else {
			tr.TemporalPatternIndex, tr.TemporalPattern = temporalPatternMatchWith(recallOpts.Experiment.temporalPatterns(), query)
		}
	}
	// A time window is applied inside each index, before its top-N cut, so
	// every index contributes its best in-window candidates. Cutting first
	// and filtering after would leave low-IDF queries (terms in nearly
	// every fact, tie-broken by fact ID) with no in-window candidates at
	// all. The exact filter further down still runs as the final word.
	window := store.TimeWindow{Since: recallOpts.Since, Before: recallOpts.Before, Meta: recallOpts.Meta,
		Projects: recallOpts.Experiment.scope()}
	// A project scope is not a filter here: it narrows each index's search
	// without widening its candidate pool, so a scoped recall takes the
	// same number of candidates per index as an unscoped one.
	filtered := !window.IsZero() || !window.Meta.IsZero()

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

	rx, storeHasTool, err := recallOpts.Experiment.forStore(func() (bool, error) {
		return db.Store.HasSource(types.SourceTool)
	})
	if err != nil {
		return types.RecallResult{Query: query}, err
	}
	if tr != nil {
		tr.StoreHasTool = storeHasTool
	}
	fullScan := storeLen < db.config.FullScanThreshold
	if rx != nil && rx.CappedPath {
		fullScan = false
	}

	// Per-index candidate limit. Full scan asks each index for the whole
	// store so the ranking covers everything; above the threshold each index
	// contributes a bounded candidate pool.
	perIndexLimit := indexLimit
	if rx != nil && rx.CandidateLimit > 0 {
		perIndexLimit = rx.CandidateLimit
	}
	if filtered && perIndexLimit < windowCandidatePool {
		perIndexLimit = windowCandidatePool
	}
	if fullScan {
		perIndexLimit = storeLen
	}
	if tr != nil {
		tr.FullScan = fullScan
		tr.IndexLimit = indexLimit
		tr.PerIndexLimit = perIndexLimit
		tr.Filtered = filtered
	}

	// Every enabled index is consulted in BOTH modes. It used to be only the
	// keyword index below FullScanThreshold, which silently made the opt-in
	// embedding index dead code for any store under 10k facts — i.e. for
	// almost every real store, and for every question in the benchmark.
	var fallbackScored bool
	userBoost, provenance := 1.0, ""
	if db.keywordIndex != nil {
		kwIndex := rx.keywordIndex(db.keywordIndex)
		userBoost, provenance = keywordUserBoost(kwIndex), keywordProvenance(kwIndex)
		kwQuery := func(limit int) []types.ScoredFact {
			if tkq, ok := kwIndex.(tokenKeywordQuerier); ok && rx.filtersTokens() {
				tokens, dropped := db.experimentTokens(query, storeLen, rx)
				var kt *KeywordTrace
				if tr != nil {
					kt = &KeywordTrace{}
					tr.Keyword = kt
				}
				res := tkq.queryTokens(tokens, limit, window, kt, topK)
				if kt != nil {
					kt.DroppedTokens = dropped
				}
				return res
			} else if tq, ok := kwIndex.(tracedKeywordQuerier); ok && tr != nil {
				tr.Keyword = &KeywordTrace{}
				return tq.queryTraced(query, limit, window, tr.Keyword, topK)
			}
			return kwIndex.Query(query, limit, window)
		}
		kwStart := time.Now()
		var kwResults []types.ScoredFact
		if rx.weightsPool(recallOpts.Downweight, fullScan) {
			pool, depth, err := db.weightedPool(perIndexLimit, kwQuery, userBoost, recallOpts.Downweight)
			if err != nil {
				return types.RecallResult{Query: query}, err
			}
			kwResults = pool
			if tr != nil && tr.Keyword != nil {
				tr.Keyword.keepPool(pool, depth)
			}
		} else {
			kwResults = kwQuery(perIndexLimit)
		}
		if tr != nil {
			tr.KeywordMs = float64(time.Since(kwStart).Microseconds()) / 1000
		}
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
		if tr != nil {
			tr.FallbackScored = true
			tr.FallbackScoredCount = len(allFacts)
		}
	}

	// Recency contributes candidates only above the full-scan threshold, as
	// it always has. Adding it to the full-scan path was tried
	// and measured: it ranks by recency, which is close to orthogonal to
	// relevance here, and cost ~2 points of session recall@5 on LongMemEval.
	// Below the threshold it still does its real job further down — temporal
	// EXPANSION around the top anchors — which is a different mechanism.
	if !fullScan && db.config.EnableTemporalIndex && rx.temporalHint(query) != "" && (rx == nil || !rx.NoRecency) {
		recent, err := db.Store.RecentIDs(window, perIndexLimit)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		if len(recent) > 0 {
			// Newest scores 1, falling linearly with position.
			contrib := make(map[types.FactID]float64, len(recent))
			for i, id := range recent {
				contrib[id] = 1.0 - float64(i)/float64(len(recent))
			}
			indexContributions["temporal"] = contrib
			indexRankings["temporal"] = recent
			if tr != nil {
				tr.Recency = traceRankedIDs(recent, contrib, topK)
			}
		}
	}

	if db.embeddingIndex != nil {
		embQuery := func(limit int) []types.ScoredFact {
			return db.embeddingIndex.QueryScoped(query, limit, window.Since, window.Before, window.Meta, window.Projects)
		}
		var embResults []types.ScoredFact
		if rx.weightsPool(recallOpts.Downweight, fullScan) {
			pool, _, err := db.weightedPool(rx.embeddingLimit(perIndexLimit, fullScan), embQuery, 1, recallOpts.Downweight)
			if err != nil {
				return types.RecallResult{Query: query}, err
			}
			embResults = pool
		} else {
			embResults = embQuery(rx.embeddingLimit(perIndexLimit, fullScan))
		}
		if len(embResults) > 0 {
			contrib := make(map[types.FactID]float64, len(embResults))
			order := make([]types.FactID, 0, len(embResults))
			for _, sf := range embResults {
				contrib[sf.FactID] = sf.Score
				order = append(order, sf.FactID)
			}
			indexContributions["embedding"] = contrib
			indexRankings["embedding"] = order
			if tr != nil {
				tr.Embedding = traceRankedIDs(order, contrib, topK)
			}
		} else if tr != nil {
			tr.Embedding = &IndexTrace{}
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
	combination = rx.combination(combination, fallbackScored)
	if tr != nil {
		tr.Combination = combination
	}
	fusionWeights := rx.fusionWeights(combination)
	if fusionWeights == FusionWeightsLists {
		if err := db.weightRankings(indexRankings, indexContributions, userBoost, provenance, recallOpts.Downweight); err != nil {
			return types.RecallResult{Query: query}, err
		}
	}
	if combination == "rrf" {
		rrfK := db.config.RRFK
		if rrfK <= 0 {
			rrfK = defaultRRFK
		}
		if tr != nil {
			tr.RRFK = rrfK
		}
		for indexName, order := range indexRankings {
			weight := db.indexWeight(indexName)
			if indexName == "embedding" {
				weight = rx.embeddingWeight(weight)
			}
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
	// padFloor is the score the full-scan floor gave unmatched facts, 0
	// when it padded none.
	var padFloor float64
	if fullScan && !fallbackScored && db.keywordIndex != nil && rx.floorPads() {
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
				if tr != nil {
					tr.FloorPadded++
				}
			}
		}
		padFloor = floor
		if tr != nil {
			tr.Floor = floor
		}
	}

	// Fallback: if no results but store has facts, try keyword scoring.
	// With a metadata filter only the matching facts are candidates, so
	// score just those: scoring the whole store in Go costs seconds at tens
	// of thousands of facts, and the exact filter below would discard all
	// but the matching ones anyway.
	if len(allResults) == 0 && storeLen > 0 {
		allFacts, err := db.Store.AllMatchingMeta(window.Meta)
		if err == nil {
			for _, f := range allFacts {
				score := llm.ScoreRelevanceSimple(query, f.Content)
				if score > 0 {
					allResults[f.ID] = score
				}
			}
		}
		if tr != nil {
			tr.NoMatchFallback = true
			tr.NoMatchFallbackCount = len(allResults)
		}
	}

	// Read-time query-aware down-weighting: multiply each candidate's combined
	// score by the caller-supplied factor before ranking, so demoted classes
	// (e.g. captured tool outputs / past-answer echoes for a synthesis query)
	// fall below substantive facts and don't survive the top-N truncation.
	// Requires the candidate's content, so materialize the pool once here.
	// RecallExperiment.FusionWeights moves Downweight into the index lists
	// ("lists") or adds the user boost here ("fused").
	downweight := recallOpts.Downweight
	if fusionWeights == FusionWeightsLists {
		downweight = nil
	}
	boostFused := fusionWeights == FusionWeightsFused && userBoost != 1
	// RecallExperiment.RecencyHalfLife lifts newer facts in the same pass.
	halfLife, recencyNow, recencyWeight, lift := rx.recencyLifts()
	loc := rx.locationPrior()
	if (downweight != nil || boostFused || lift || loc != nil) && len(allResults) > 0 {
		ids := make([]types.FactID, 0, len(allResults))
		for fid := range allResults {
			ids = append(ids, fid)
		}
		var dt *DownweightTrace
		if tr != nil {
			dt = &DownweightTrace{PoolSize: len(ids)}
			tr.Downweight = dt
		}
		cands, err := db.Store.GetMany(ids)
		if err == nil {
			for i := range cands {
				w := 1.0
				if downweight != nil {
					w = downweight(cands[i])
				}
				if boostFused && isUserFact(cands[i], provenance) {
					w *= userBoost
				}
				if lift && allResults[cands[i].ID] > padFloor {
					w *= WeightedRecencyLift(recencyNow.Sub(cands[i].Timestamp), halfLife, recencyWeight)
				}
				if loc != nil && allResults[cands[i].ID] > padFloor {
					w *= loc.weightFact(cands[i])
				}
				if w != 1.0 {
					if dt != nil {
						before := allResults[cands[i].ID]
						dt.Changed = append(dt.Changed, DownweightedFact{ID: cands[i].ID, Weight: w, Before: before, After: before * w})
					}
					allResults[cands[i].ID] *= w
				}
			}
		} else if dt != nil {
			dt.Error = err.Error()
		}
		if dt != nil {
			sort.Slice(dt.Changed, func(i, j int) bool { return dt.Changed[i].ID < dt.Changed[j].ID })
			dt.ChangedTotal = len(dt.Changed)
			if len(dt.Changed) > topK {
				dt.Changed = dt.Changed[:topK]
			}
		}
	}

	// Sort by combined score
	rankedList := make([]ranked, 0, len(allResults))
	for fid, score := range allResults {
		rankedList = append(rankedList, ranked{fid, score})
	}
	sortRanked(rankedList)
	if tr != nil {
		tr.PreExpansion = traceRanked(rankedList, topK)
	}

	// Temporal expansion
	temporalHint := rx.temporalHint(query)
	if temporalHint != "" && db.config.EnableTemporalIndex && len(rankedList) > 0 && rx.expands() {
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
			var et *ExpansionTrace
			var expandedBy map[types.FactID]types.FactID
			if tr != nil {
				et = &ExpansionTrace{Anchors: traceRanked(rankedList[:len(anchors)], len(anchors)).Items}
				tr.Expansion = et
				expandedBy = make(map[types.FactID]types.FactID)
			}
			for i, anchorID := range anchors {
				contextIDs, err := db.Store.Neighbors(anchorID, 5)
				if err != nil {
					return types.RecallResult{Query: query}, err
				}
				for _, cid := range contextIDs {
					if rankedList[i].score > expandedIDs[cid] {
						expandedIDs[cid] = rankedList[i].score
						if expandedBy != nil {
							expandedBy[cid] = anchorID
						}
					}
				}
			}

			// Preserve original scores, only score newly expanded facts
			originalScores := make(map[types.FactID]float64, len(rankedList))
			for _, r := range rankedList {
				originalScores[r.factID] = r.score
			}
			var neighbours []Neighbour
			for fid, anchorScore := range expandedIDs {
				if existing, exists := originalScores[fid]; !exists {
					fact, err := db.Store.Get(fid)
					if err == nil && fact != nil {
						relevance := llm.ScoreRelevanceSimple(query, fact.Content)
						raw := relevance
						if combination == "rrf" {
							// Fused scores top out near 1/61, so a raw 0..1
							// relevance would put loosely related neighbours
							// above every real hit. Keep them on the fused
							// scale: below their anchor, ordered by relevance.
							relevance = anchorScore * 0.99 * (0.5 + 0.5*relevance)
						}
						originalScores[fid] = relevance
						if et != nil {
							neighbours = append(neighbours, Neighbour{ID: fid, Anchor: expandedBy[fid], Relevance: raw, Score: relevance})
						}
					} else if et != nil {
						neighbours = append(neighbours, Neighbour{ID: fid, Anchor: expandedBy[fid], Missing: true})
					}
				} else if et != nil {
					neighbours = append(neighbours, Neighbour{ID: fid, Anchor: expandedBy[fid], AlreadyRanked: true, Score: existing})
				}
			}
			if et != nil {
				sort.Slice(neighbours, func(i, j int) bool { return neighbours[i].ID < neighbours[j].ID })
				et.NeighboursTotal = len(neighbours)
				if len(neighbours) > topK {
					neighbours = neighbours[:topK]
				}
				et.Neighbours = neighbours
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
		in, err := db.Store.InWindow(ids, window)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		kept := rankedList[:0]
		for _, r := range rankedList {
			if in[r.factID] {
				kept = append(kept, r)
			}
		}
		rankedList = kept
		if tr != nil {
			tr.DroppedByWindow = traceDropped(ids, rankedList, topK)
		}
	}

	// Exact metadata filter, for the same reasons: temporal expansion, the
	// full-scan floor, the no-match fallback and in-memory vectors all add
	// facts no index filtered.
	if !window.Meta.IsZero() {
		ids := make([]types.FactID, len(rankedList))
		for i, r := range rankedList {
			ids[i] = r.factID
		}
		match, err := db.Store.MatchingMeta(ids, window.Meta)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		kept := rankedList[:0]
		for _, r := range rankedList {
			if match[r.factID] {
				kept = append(kept, r)
			}
		}
		rankedList = kept
		if tr != nil {
			tr.DroppedByMeta = traceDropped(ids, rankedList, topK)
		}
	}

	// Exact project scope (the scope-in-index experiment), for the same
	// reasons again.
	if window.Projects != nil {
		ids := make([]types.FactID, len(rankedList))
		for i, r := range rankedList {
			ids[i] = r.factID
		}
		in, err := db.Store.FactIDsInProjects(window.Projects)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		kept := rankedList[:0]
		for _, r := range rankedList {
			if in[r.factID] {
				kept = append(kept, r)
			}
		}
		rankedList = kept
		if tr != nil {
			tr.DroppedByScope = traceDropped(ids, rankedList, topK)
		}
	}

	if tr != nil {
		tr.Final = traceRanked(rankedList, topK)
		tr.Cut = maxFacts
	}

	// Select facts by token budget or max_facts. Sharing bookkeeping
	// never makes the cut (see memoryFacts), so the selection walks past
	// it to keep the result full.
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
		limit := len(rankedList)
		if maxFacts > 0 {
			limit = maxFacts
		}
		pool, scores, err := db.memoryFacts(rankedList, limit)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		candidates := make([]candidate, 0, len(pool))
		for i, f := range pool {
			candidates = append(candidates, candidate{f, scores[i]})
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
		facts, _, err = db.memoryFacts(rankedList, maxFacts)
		if err != nil {
			return types.RecallResult{Query: query}, err
		}
		for _, f := range facts {
			tokensUsed += f.TokenCount()
		}
	}

	if tr != nil {
		tr.Returned = make([]types.FactID, len(facts))
		for i, f := range facts {
			tr.Returned[i] = f.ID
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

// isBookkeeping reports whether a fact records sharing activity rather
// than anything the user said or did: a share-event (share, unshare, or
// an own-root delete) names fact ids and counts, never content, so it
// can only crowd real memories out of a recall.
func isBookkeeping(f types.Fact) bool {
	return f.Metadata["kind"] == "share-event"
}

// memoryFacts returns up to n facts from list, best first, with their
// scores, skipping bookkeeping and facts no longer stored. It reads in
// chunks of what is still missing, so a list whose head is all memory
// costs one read.
func (db *MemoryDB) memoryFacts(list []ranked, n int) ([]types.Fact, []float64, error) {
	var facts []types.Fact
	var scores []float64
	for start := 0; start < len(list) && len(facts) < n; {
		end := min(start+n-len(facts), len(list))
		ids := make([]types.FactID, 0, end-start)
		score := make(map[types.FactID]float64, end-start)
		for _, r := range list[start:end] {
			ids = append(ids, r.factID)
			score[r.factID] = r.score
		}
		got, err := db.Store.GetMany(ids)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range got {
			if !isBookkeeping(f) {
				facts = append(facts, f)
				scores = append(scores, score[f.ID])
			}
		}
		start = end
	}
	return facts, scores, nil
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
			"recalls": int(db.stats.Recalls.Load()),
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
	db.stats.Recalls.Store(int64(statsRecalls))

	// The keyword index is persisted in SQLite (FTS5) and maintained at write
	// time, so it needs no build here. The temporal (and opt-in embedding)
	// indexes are built lazily on the first Recall in this process
	// (ensureIndexesBuilt). This makes Load O(1) wrt fact count — `shmem add`
	// from hooks no longer pays a rebuild tax. SQLite remains ground truth, so
	// a later build sees every fact written between Open and the first read.

	return db, nil
}

// adoptIndexes takes over prev's built embedding index when both handles
// use the same embedder, pointing it at this handle's store, so a reload
// doesn't probe the embedder or rescan for facts without vectors from the
// start. Its next use embeds whatever was added since (see
// EmbeddingIndex.Refresh).
func (db *MemoryDB) adoptIndexes(prev *MemoryDB) {
	if prev == nil || db.embeddingIndex == nil || prev.embeddingIndex == nil {
		return
	}
	if !prev.embeddingIndex.IsBuilt() || prev.embeddingIndex.ModelID() != db.embeddingIndex.ModelID() {
		return
	}
	prev.embeddingIndex.Rebind(db.Store)
	prev.embeddingIndex.SetBuildLock(filepath.Join(db.path, "facts", "embed-build.lock"))
	db.embeddingIndex = prev.embeddingIndex
}

// ensureIndexesBuilt hydrates the in-process indexes (today, the embedding
// index) from SQLite if they have not yet been built in this process. Cheap (atomic check + already-
// run sync.Once) on the hot path; the first call pays the historical rebuild
// cost.
//
// Concurrency: the build runs under db.mu.Lock so no concurrent Insert can
// commit a write to SQLite between the index's snapshot of the store and the
// `built = true` flip. Without that exclusion, a fact written during the
// build window would be in SQLite but missing from the index until process
// restart. The per-index sync.Once still serializes simultaneous first-
// callers; this method only needs to do real work once per process.
func (db *MemoryDB) ensureIndexesBuilt() error {
	if db.embeddingIndex != nil && db.embeddingIndex.NeedsRefresh() {
		db.mu.Lock()
		db.embeddingIndex.Refresh()
		db.mu.Unlock()
	}
	needsBuild := false
	if db.keywordIndex != nil && !db.keywordIndex.IsBuilt() {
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
		Recalls:      int(db.stats.Recalls.Load()),
	}
	if db.keywordIndex != nil {
		ms.KeywordIndexSize = db.keywordIndex.Len()
	}
	if db.config.EnableTemporalIndex {
		// Timestamps live in SQLite (fact_times), so there is nothing to
		// build: the index is always current.
		n, err := db.Store.CountTimes()
		if err != nil {
			return MemoryStats{}, err
		}
		ms.TemporalIndexEnabled = true
		ms.TemporalIndexBuilt = true
		ms.TemporalIndexSize = n
	}
	if db.embeddingIndex != nil {
		ms.EmbeddingIndexEnabled = true
		ms.EmbeddingIndexSize = db.embeddingIndex.Len()
	}
	return ms, nil
}

// EmbeddingModel returns the model id the embedding index stores vectors
// under, "" when the index is off.
func (db *MemoryDB) EmbeddingModel() string {
	if db.embeddingIndex == nil {
		return ""
	}
	return db.embeddingIndex.ModelID()
}

// BackfillEmbeddings embeds every fact that has no vector yet, in the
// foreground and without the per-recall budget, and returns how many it
// embedded. The embedder's model must be ready (see llm.FetchEmbedder).
// progress, when non-nil, is called after each batch. A no-op when the
// embedding index is off.
func (db *MemoryDB) BackfillEmbeddings(progress func(done, total int)) (int, error) {
	if db.embeddingIndex == nil {
		return 0, nil
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.embeddingIndex.Backfill(progress)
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
	return classifyTemporalRegexWith(temporalPatterns, query)
}

// classifyTemporalRegexWith is classifyTemporalRegex over a given pattern
// list (RecallExperiment.temporalPatterns).
func classifyTemporalRegexWith(patterns []*regexp.Regexp, query string) string {
	for _, p := range patterns {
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
