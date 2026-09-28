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
	ScoreCombination string `json:"score_combination"` // "max", "sum", "weighted"

	// Weights for weighted combination. SemanticWeight applies to the dense
	// embedding index.
	KeywordWeight  float64 `json:"keyword_weight"`
	TemporalWeight float64 `json:"temporal_weight"`
	SemanticWeight float64 `json:"semantic_weight"`
}

// DefaultMemoryConfig returns sensible defaults.
func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{
		EnableKeywordIndex:  true,
		EnableTemporalIndex: true,
		FullScanThreshold:   10000,
		DefaultMaxFacts:     50,
		ScoreCombination:    "max",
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
	// keyword/temporal indexes — no cost for write-only processes (hooks).
	if embedder := llm.EmbedderFromEnv(); embedder != nil {
		// Persist vectors through the fact store so a reload loads them from
		// disk and embeds only new facts, instead of re-embedding the whole
		// corpus on every process start / cache reload.
		db.embeddingIndex = index.NewPersistentEmbeddingIndex(embedder, factStore)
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

	// When a time filter is active we must not let the per-index top-N
	// truncate before the filter runs — otherwise low-IDF queries (terms
	// present in nearly all facts) get tie-broken by fact ID and the
	// resulting candidate set has no meaningful overlap with the time
	// window. Pass an unlimited index lookup in that case; the time filter
	// and final maxFacts truncation below clamp the result.
	var recallOpts RecallOptions
	if len(opts) > 0 {
		recallOpts = opts[0]
	}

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
	for _, o := range opts {
		if !o.Since.IsZero() || !o.Before.IsZero() {
			indexLimit = 0
			break
		}
	}

	fullScan := storeLen < db.config.FullScanThreshold

	if fullScan {
		// Full-scan mode: use keyword index for all facts
		if db.keywordIndex != nil {
			kwResults := db.keywordIndex.Query(query, storeLen)
			for _, sf := range kwResults {
				allResults[sf.FactID] = sf.Score
			}
			// Include ALL facts with minimum score — use index IDs, not Store.All()
			for _, fid := range db.keywordIndex.AllFactIDs() {
				if _, exists := allResults[fid]; !exists {
					allResults[fid] = 0.001
				}
			}
		} else {
			// Fallback: score all facts with ScoreRelevanceSimple
			allFacts, err := db.Store.All()
			if err != nil {
				return types.RecallResult{Query: query}, err
			}
			for _, f := range allFacts {
				score := llm.ScoreRelevanceSimple(query, f.Content)
				if score < 0.001 {
					score = 0.001
				}
				allResults[f.ID] = score
			}
		}
	} else {
		// Use indexes for larger datasets
		if db.keywordIndex != nil {
			kwResults := db.keywordIndex.Query(query, indexLimit)
			contrib := make(map[types.FactID]float64)
			for _, sf := range kwResults {
				contrib[sf.FactID] = sf.Score
			}
			indexContributions["keyword"] = contrib
		}

		if db.temporalIndex != nil {
			isTemporal := classifyTemporalRegex(query) != ""
			if isTemporal {
				tempResults := db.temporalIndex.Query(query, indexLimit)
				contrib := make(map[types.FactID]float64)
				for _, sf := range tempResults {
					contrib[sf.FactID] = sf.Score
				}
				indexContributions["temporal"] = contrib
			}
		}

		if db.embeddingIndex != nil {
			embResults := db.embeddingIndex.Query(query, indexLimit)
			contrib := make(map[types.FactID]float64)
			for _, sf := range embResults {
				contrib[sf.FactID] = sf.Score
			}
			indexContributions["embedding"] = contrib
		}
	}

	// Combine scores from different indexes
	for indexName, results := range indexContributions {
		for factID, score := range results {
			switch db.config.ScoreCombination {
			case "max":
				if existing, ok := allResults[factID]; !ok || score > existing {
					allResults[factID] = score
				}
			case "sum":
				allResults[factID] += score
			case "weighted":
				weight := 1.0
				switch indexName {
				case "keyword":
					weight = db.config.KeywordWeight
				case "temporal":
					weight = db.config.TemporalWeight
				case "embedding":
					weight = db.config.SemanticWeight
				}
				allResults[factID] += score * weight
			default:
				// Default to max
				if existing, ok := allResults[factID]; !ok || score > existing {
					allResults[factID] = score
				}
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
	type ranked struct {
		factID types.FactID
		score  float64
	}
	rankedList := make([]ranked, 0, len(allResults))
	for fid, score := range allResults {
		rankedList = append(rankedList, ranked{fid, score})
	}
	sort.Slice(rankedList, func(i, j int) bool {
		return rankedList[i].score > rankedList[j].score
	})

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
			expandedIDs := make(map[types.FactID]bool)
			for _, anchorID := range anchors {
				contextIDs := db.temporalIndex.GetContext(anchorID, 5)
				for _, cid := range contextIDs {
					expandedIDs[cid] = true
				}
			}

			// Preserve original scores, only score newly expanded facts
			originalScores := make(map[types.FactID]float64, len(rankedList))
			for _, r := range rankedList {
				originalScores[r.factID] = r.score
			}
			for fid := range expandedIDs {
				if _, exists := originalScores[fid]; !exists {
					fact, err := db.Store.Get(fid)
					if err == nil && fact != nil {
						originalScores[fid] = llm.ScoreRelevanceSimple(query, fact.Content)
					}
				}
			}

			// Re-rank
			rankedList = rankedList[:0]
			for fid, score := range originalScores {
				rankedList = append(rankedList, ranked{fid, score})
			}
			sort.Slice(rankedList, func(i, j int) bool {
				return rankedList[i].score > rankedList[j].score
			})
		}
	}

	// Apply time filters (since/before)
	var timeOpts RecallOptions
	if len(opts) > 0 {
		timeOpts = opts[0]
	}
	if !timeOpts.Since.IsZero() || !timeOpts.Before.IsZero() {
		filtered := rankedList[:0]
		for _, r := range rankedList {
			f, err := db.Store.Get(r.factID)
			if err != nil || f == nil {
				continue
			}
			if !timeOpts.Since.IsZero() && f.Timestamp.Before(timeOpts.Since) {
				continue
			}
			if !timeOpts.Before.IsZero() && f.Timestamp.After(timeOpts.Before) {
				continue
			}
			filtered = append(filtered, r)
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
		topIDs := make([]types.FactID, 0, maxFacts)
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
				if v, ok := cfg["score_combination"].(string); ok {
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
