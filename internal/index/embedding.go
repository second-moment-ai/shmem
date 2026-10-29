package index

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

const embedBatchSize = 100

// MaxEmbedContentBytes caps how much of a fact's content is sent to the
// embedder. Embedders have a hard context window (nomic-embed-text ~2K
// tokens); an oversized fact returns a 400 that, un-truncated, aborted the
// whole index build. This is the first-line reducer; the per-item skip in
// embedFacts is the backstop for content that still exceeds the window after
// truncation. Facts are stored/returned in full — only the embed input is
// capped, mirroring the keyword index's content cap.
const MaxEmbedContentBytes = 6000

// VectorStore persists embedding vectors so the index doesn't re-embed the
// whole corpus on every process start / cache reload. Keyed by model so
// switching embedders re-embeds into a fresh space. *store.FactStore
// satisfies this structurally (no index→store import needed).
type VectorStore interface {
	LoadVectors(model string) (map[types.FactID][]float32, error)
	SaveVectors(model string, vecs map[types.FactID][]float32) error
	DeleteVector(model string, id types.FactID) error
}

// EmbeddingIndex is a dense-vector similarity index backed by a pluggable
// Embedder. Facts are embedded on BuildFrom, persisted via an optional
// VectorStore, and ranked at query time by cosine similarity.
//
// Build is lazy: the db package calls BuildFrom on the first Recall. With a
// VectorStore, BuildFrom loads persisted vectors and embeds only facts that
// don't have one yet — so a reload costs a disk read plus embedding of the
// delta, not a full re-embed. Add/Remove keep the store in sync incrementally.
type EmbeddingIndex struct {
	embedder llm.Embedder
	model    string
	vstore   VectorStore // optional; nil = in-memory only (no persistence)
	vectors  map[types.FactID][]float32
	mu       sync.RWMutex

	built     atomic.Bool
	buildOnce sync.Once
	buildErr  error
}

// NewEmbeddingIndex creates an in-memory-only EmbeddingIndex (no persistence).
func NewEmbeddingIndex(e llm.Embedder) *EmbeddingIndex {
	return NewPersistentEmbeddingIndex(e, nil)
}

// NewPersistentEmbeddingIndex creates an EmbeddingIndex that persists vectors
// through vs (may be nil for in-memory-only).
func NewPersistentEmbeddingIndex(e llm.Embedder, vs VectorStore) *EmbeddingIndex {
	model := ""
	if e != nil {
		model = e.ModelID()
	}
	return &EmbeddingIndex{
		embedder: e,
		model:    model,
		vstore:   vs,
		vectors:  make(map[types.FactID][]float32),
	}
}

// IsBuilt reports whether the index has been hydrated from a fact source.
func (e *EmbeddingIndex) IsBuilt() bool { return e.built.Load() }

// BuildFrom hydrates the index: load persisted vectors, then embed only the
// facts that don't have one yet (and persist those). A reload therefore pays
// a disk read plus the embedding of new facts, not a full re-embed. Safe to
// call from many goroutines (sync.Once).
func (e *EmbeddingIndex) BuildFrom(src FactSource) error {
	e.buildOnce.Do(func() {
		facts, err := src.All()
		if err != nil {
			e.buildErr = fmt.Errorf("load facts for embedding index: %w", err)
			return
		}

		vectors := map[types.FactID][]float32{}
		if e.vstore != nil {
			if loaded, lerr := e.vstore.LoadVectors(e.model); lerr != nil {
				warn.Warnf("embedding", "load persisted vectors failed, re-embedding: %v", lerr)
			} else {
				vectors = loaded
			}
		}

		// Embed only facts missing a persisted vector.
		var missing []types.Fact
		for _, f := range facts {
			if _, ok := vectors[f.ID]; !ok {
				missing = append(missing, f)
			}
		}
		fresh := e.embedFacts(missing)
		for id, v := range fresh {
			vectors[id] = v
		}
		if e.vstore != nil && len(fresh) > 0 {
			if serr := e.vstore.SaveVectors(e.model, fresh); serr != nil {
				warn.Warnf("embedding", "persist new vectors failed (in-memory only this run): %v", serr)
			}
		}

		e.mu.Lock()
		e.vectors = vectors
		e.mu.Unlock()
		e.built.Store(true)
	})
	return e.buildErr
}

// embedFacts embeds facts in batches, truncating each input to
// MaxEmbedContentBytes. A batch that fails (e.g. one fact still exceeds the
// model's context window) is retried per-item so a single bad fact can't abort
// the whole build; items that still fail are skipped and counted. Returns the
// vectors it successfully produced.
func (e *EmbeddingIndex) embedFacts(facts []types.Fact) map[types.FactID][]float32 {
	out := make(map[types.FactID][]float32, len(facts))
	skipped := 0
	for i := 0; i < len(facts); i += embedBatchSize {
		end := i + embedBatchSize
		if end > len(facts) {
			end = len(facts)
		}
		batch := facts[i:end]
		texts := make([]string, len(batch))
		for j, f := range batch {
			texts[j] = truncateForEmbed(f.Content)
		}
		embs, err := e.embedder.Embed(texts)
		if err == nil && len(embs) == len(batch) {
			for j, f := range batch {
				out[f.ID] = embs[j]
			}
			continue
		}
		// Batch failed — fall back to per-item so one bad fact doesn't lose
		// the whole batch. Skip items that still fail (over-context outliers).
		for _, f := range batch {
			one, oerr := e.embedder.Embed([]string{truncateForEmbed(f.Content)})
			if oerr != nil || len(one) == 0 {
				skipped++
				continue
			}
			out[f.ID] = one[0]
		}
	}
	if skipped > 0 {
		warn.Warnf("embedding", "%d fact(s) skipped (content exceeds embedder context window even after truncation); still keyword-searchable", skipped)
	}
	return out
}

// truncateForEmbed caps embed input at MaxEmbedContentBytes (see const).
func truncateForEmbed(content string) string {
	if len(content) > MaxEmbedContentBytes {
		return content[:MaxEmbedContentBytes]
	}
	return content
}

// Add embeds and persists a single fact's vector. No-op if the index hasn't
// been built (BuildFrom will pick the fact up as "missing" later).
func (e *EmbeddingIndex) Add(fact types.Fact) {
	if !e.built.Load() {
		return
	}
	embs, err := e.embedder.Embed([]string{truncateForEmbed(fact.Content)})
	if err != nil || len(embs) == 0 {
		return
	}
	e.mu.Lock()
	e.vectors[fact.ID] = embs[0]
	e.mu.Unlock()
	if e.vstore != nil {
		if serr := e.vstore.SaveVectors(e.model, map[types.FactID][]float32{fact.ID: embs[0]}); serr != nil {
			warn.Warnf("embedding", "persist vector for %s failed: %v", fact.ID, serr)
		}
	}
}

// Remove deletes a fact's vector from memory and the persistent store.
func (e *EmbeddingIndex) Remove(factID types.FactID) {
	e.mu.Lock()
	delete(e.vectors, factID)
	e.mu.Unlock()
	if e.vstore != nil {
		_ = e.vstore.DeleteVector(e.model, factID)
	}
}

// Query embeds the query and returns facts ranked by cosine similarity.
// Returns nil if the index hasn't been built or the embed call fails.
func (e *EmbeddingIndex) Query(query string, limit int) []types.ScoredFact {
	return e.QueryWhere(query, limit, nil)
}

// QueryWhere is Query over only the facts keep accepts (all of them when keep
// is nil), so limit applies after the restriction rather than before it.
func (e *EmbeddingIndex) QueryWhere(query string, limit int, keep func(types.FactID) bool) []types.ScoredFact {
	if !e.built.Load() {
		return nil
	}
	embs, err := e.embedder.Embed([]string{query})
	if err != nil || len(embs) == 0 {
		return nil
	}
	queryVec := embs[0]

	e.mu.RLock()
	results := make([]types.ScoredFact, 0, len(e.vectors))
	for fid, vec := range e.vectors {
		if keep != nil && !keep(fid) {
			continue
		}
		sim := cosine32(queryVec, vec)
		if sim > 0 {
			results = append(results, types.ScoredFact{FactID: fid, Score: float64(sim)})
		}
	}
	e.mu.RUnlock()

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results
}

// Rebuild replaces the index contents from the given facts (embedding all of
// them fresh) and persists them. Marks built.
func (e *EmbeddingIndex) Rebuild(facts []types.Fact) {
	vectors := e.embedFacts(facts)
	e.mu.Lock()
	e.vectors = vectors
	e.mu.Unlock()
	if e.vstore != nil && len(vectors) > 0 {
		_ = e.vstore.SaveVectors(e.model, vectors)
	}
	e.built.Store(true)
}

// Len returns the number of embedded facts.
func (e *EmbeddingIndex) Len() int {
	e.mu.RLock()
	n := len(e.vectors)
	e.mu.RUnlock()
	return n
}

// cosine32 computes cosine similarity between two float32 vectors.
func cosine32(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, normA, normB float32
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / float32(math.Sqrt(float64(normA))*math.Sqrt(float64(normB)))
}
