package index

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

const embedBatchSize = 100

// dimensionProbe is the text embedded once per build to learn the
// embedder's vector size.
const dimensionProbe = "dimension probe"

// MaxEmbedContentBytes caps how much of a fact's content is sent to the
// embedder. Embedders have a hard context window (nomic-embed-text ~2K
// tokens); an oversized fact returns a 400 that, un-truncated, aborted the
// whole index build. This is the first-line reducer; the per-item skip in
// embedFacts is the backstop for content that still exceeds the window after
// truncation. Facts are stored/returned in full — only the embed input is
// capped, mirroring the keyword index's content cap.
const MaxEmbedContentBytes = 6000

// VectorStore holds embedding vectors and answers nearest-neighbour
// queries over them. *store.FactStore satisfies it structurally (no
// index→store import needed), keeping vectors in sqlite-vec tables.
type VectorStore interface {
	MissingVectorIDs(model string, afterRowID int64) ([]types.FactID, error)
	MaxRowID() (int64, error)
	GetMany(ids []types.FactID) ([]types.Fact, error)
	SaveVectors(model string, vecs map[types.FactID][]float32) error
	PrepareVectors(model string, dim int) error
	VectorDim(model string) (int, error)
	ResetVectors(model string) error
	NearestVectors(model string, q []float32, k int, since, before time.Time) ([]types.ScoredFact, error)
	CountVectors(model string) (int, error)
	DeleteVector(model string, id types.FactID) error
}

// EmbeddingIndex ranks facts by the cosine similarity of their embedding to
// the query's.
//
// With a VectorStore, the store holds the vectors and runs the search, so
// building the index loads nothing: BuildFrom embeds the facts that have no
// vector yet (a batch at a time, saving each), and later calls embed only
// facts added since. Without one (tests, throwaway stores) vectors are kept
// in memory and searched by brute force. Vectors a store refuses to save
// (a failed write) are kept in memory too, and searched alongside it.
type EmbeddingIndex struct {
	embedder llm.Embedder
	model    string

	mu       sync.RWMutex
	vstore   VectorStore // nil = in-memory only
	lockPath string      // cross-process lock held while embedding missing facts
	// scanRid is how far the store has been searched for facts without a
	// vector; it moves only past a pass that embedded everything it found.
	scanRid int64
	mem     memVectors

	// stale marks a built index whose store was reopened (see Rebind).
	stale     atomic.Bool
	refreshMu sync.Mutex

	built     atomic.Bool
	buildOnce sync.Once
	buildErr  error
}

// NewEmbeddingIndex creates an in-memory-only EmbeddingIndex (no persistence).
func NewEmbeddingIndex(e llm.Embedder) *EmbeddingIndex {
	return NewPersistentEmbeddingIndex(e, nil)
}

// NewPersistentEmbeddingIndex creates an EmbeddingIndex whose vectors live
// in vs (may be nil for in-memory-only).
func NewPersistentEmbeddingIndex(e llm.Embedder, vs VectorStore) *EmbeddingIndex {
	model := ""
	if e != nil {
		model = e.ModelID()
	}
	return &EmbeddingIndex{embedder: e, model: model, vstore: vs}
}

// ModelID is the embedder's model id, which keys its stored vectors.
func (e *EmbeddingIndex) ModelID() string { return e.model }

// store returns the vector store, read under the lock Rebind writes it with.
func (e *EmbeddingIndex) store() VectorStore {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.vstore
}

// SetBuildLock names the lock file held while embedding missing facts, so
// concurrent processes opening the same store don't each embed the same
// backlog: the first embeds and saves, the rest wait and find nothing left
// to do. The model id is folded into the name, so builds for different
// models don't wait on each other.
func (e *EmbeddingIndex) SetBuildLock(path string) {
	if path != "" {
		sum := sha256.Sum256([]byte(e.model))
		path += "-" + hex.EncodeToString(sum[:6])
	}
	e.mu.Lock()
	e.lockPath = path
	e.mu.Unlock()
}

// IsBuilt reports whether the index has been hydrated from a fact source.
func (e *EmbeddingIndex) IsBuilt() bool { return e.built.Load() }

// BuildFrom readies the index. With a VectorStore it embeds and saves the
// facts that have no vector yet, never reading src; without one it embeds
// every fact in src into memory. Safe to call from many goroutines.
func (e *EmbeddingIndex) BuildFrom(src FactSource) error {
	e.buildOnce.Do(func() {
		vs := e.store()
		if vs == nil {
			facts, err := src.All()
			if err != nil {
				e.buildErr = fmt.Errorf("load facts for embedding index: %w", err)
				return
			}
			e.Rebuild(facts)
			return
		}
		// The embedder decides the dimension. Vectors stored under this
		// model id at another size can't be searched with its queries, so
		// they are dropped and their facts embedded again. Preparing the
		// table takes over vectors an older store kept elsewhere, before
		// anything is judged missing.
		if probe, err := e.embedder.Embed([]string{dimensionProbe}); err == nil && len(probe) == 1 {
			dim := len(probe[0])
			if have, derr := vs.VectorDim(e.model); derr == nil && have != 0 && have != dim {
				warn.Warnf("embedding", "stored %s vectors have %d dimensions, the embedder makes %d: re-embedding", e.model, have, dim)
				if rerr := vs.ResetVectors(e.model); rerr != nil {
					warn.Warnf("embedding", "drop stale vectors failed: %v", rerr)
				}
			}
			if perr := vs.PrepareVectors(e.model, dim); perr != nil {
				warn.Warnf("embedding", "prepare vector table failed: %v", perr)
			}
		}
		if err := e.embedMissing(vs); err != nil {
			warn.Warnf("embedding", "embedding new facts failed, searching what is stored: %v", err)
		}
		e.built.Store(true)
	})
	return e.buildErr
}

// embedMissing embeds and saves every fact above scanRid that has no vector
// for this model, a batch at a time, so an interrupted pass keeps what it
// finished. Vectors the store won't take are kept in memory.
func (e *EmbeddingIndex) embedMissing(vs VectorStore) (err error) {
	e.mu.RLock()
	after, lockPath := e.scanRid, e.lockPath
	e.mu.RUnlock()
	top, err := vs.MaxRowID()
	if err != nil {
		return err
	}
	missing, err := vs.MissingVectorIDs(e.model, after)
	if err != nil {
		return err
	}
	// The watermark moves only past a pass that embedded every fact it
	// found; an embedder outage leaves them to be found again.
	incomplete := false
	defer func() {
		if err == nil && !incomplete {
			e.mu.Lock()
			e.scanRid = max(e.scanRid, top)
			e.mu.Unlock()
		}
	}()
	if len(missing) == 0 {
		return nil
	}
	if lockPath != "" {
		// Lock only when there is work, then look again: whoever held the
		// lock may have embedded it. A lock that can't be taken (say, a
		// read-only store directory) just means no coordination.
		if release, lerr := lockBuild(lockPath); lerr == nil {
			defer release()
			if missing, err = vs.MissingVectorIDs(e.model, after); err != nil {
				return err
			}
		}
	}
	saveFailed := false
	for i := 0; i < len(missing); i += embedBatchSize {
		var facts []types.Fact
		if facts, err = vs.GetMany(missing[i:min(i+embedBatchSize, len(missing))]); err != nil {
			return err
		}
		fresh := e.embedFacts(facts)
		if len(fresh) < len(facts) {
			incomplete = true
		}
		if len(fresh) == 0 {
			continue
		}
		if !saveFailed {
			serr := vs.SaveVectors(e.model, fresh)
			if serr == nil {
				continue
			}
			warn.Warnf("embedding", "persist new vectors failed (in-memory only this run): %v", serr)
			saveFailed = true
		}
		e.mu.Lock()
		for id, v := range fresh {
			e.mem.put(id, v)
		}
		e.mu.Unlock()
	}
	return nil
}

// Rebind points a built index at a reopened handle on the same store and
// marks it stale, so the next Refresh embeds what was added meanwhile.
// db.Cache reopens the store whenever a write lands, its own or another
// process's.
func (e *EmbeddingIndex) Rebind(vs VectorStore) {
	e.mu.Lock()
	e.vstore = vs
	e.mu.Unlock()
	e.stale.Store(true)
}

// NeedsRefresh reports whether Rebind left the index behind its store.
func (e *EmbeddingIndex) NeedsRefresh() bool { return e.stale.Load() }

// Refresh embeds facts added since the last pass. Facts deleted meanwhile
// need nothing: the store drops their vectors with them.
func (e *EmbeddingIndex) Refresh() {
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	if !e.stale.Load() {
		return
	}
	if vs := e.store(); vs != nil {
		if err := e.embedMissing(vs); err != nil {
			warn.Warnf("embedding", "embedding new facts failed, searching what is stored: %v", err)
		}
	}
	e.stale.Store(false)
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

// Add embeds and stores a single fact's vector. No-op if the index hasn't
// been built (BuildFrom will pick the fact up as missing later).
func (e *EmbeddingIndex) Add(fact types.Fact) {
	if !e.built.Load() {
		return
	}
	embs, err := e.embedder.Embed([]string{truncateForEmbed(fact.Content)})
	if err != nil || len(embs) == 0 {
		return
	}
	if vs := e.store(); vs != nil {
		serr := vs.SaveVectors(e.model, map[types.FactID][]float32{fact.ID: embs[0]})
		if serr == nil {
			return
		}
		warn.Warnf("embedding", "persist vector for %s failed: %v", fact.ID, serr)
	}
	e.mu.Lock()
	e.mem.put(fact.ID, embs[0])
	e.mu.Unlock()
}

// Remove deletes a fact's vector.
func (e *EmbeddingIndex) Remove(factID types.FactID) {
	e.mu.Lock()
	e.mem.remove(factID)
	vs := e.vstore
	e.mu.Unlock()
	if vs != nil {
		_ = vs.DeleteVector(e.model, factID)
	}
}

// Query embeds the query and returns facts ranked by cosine similarity.
// Returns nil if the index hasn't been built or the embed call fails.
func (e *EmbeddingIndex) Query(query string, limit int) []types.ScoredFact {
	return e.QueryWindow(query, limit, time.Time{}, time.Time{})
}

// QueryWindow is Query over facts timestamped from since to before (a zero
// bound is open), so limit applies within the window rather than before it.
// A limit <= 0 returns every match.
// The store applies the bounds to the millisecond; callers needing the
// exact window recheck. Vectors held in memory are not filtered by time.
func (e *EmbeddingIndex) QueryWindow(query string, limit int, since, before time.Time) []types.ScoredFact {
	if !e.built.Load() {
		return nil
	}
	embs, err := e.embedder.Embed([]string{query})
	if err != nil || len(embs) == 0 {
		return nil
	}
	q := embs[0]

	e.mu.RLock()
	vs := e.vstore
	top := newTopK(limit)
	e.mem.search(q, top)
	e.mu.RUnlock()
	if vs != nil {
		k := limit
		if k <= 0 { // no limit: every stored vector
			if k, err = vs.CountVectors(e.model); err != nil || k == 0 {
				return top.sorted()
			}
		}
		hits, err := vs.NearestVectors(e.model, q, k, since, before)
		if err != nil {
			warn.Warnf("embedding", "vector search failed: %v", err)
		}
		for _, h := range hits {
			top.offer(h)
		}
	}
	return top.sorted()
}

// Rebuild replaces the index contents from the given facts, embedding all
// of them fresh, and marks it built. With a store the vectors are saved
// there; otherwise they are held in memory.
func (e *EmbeddingIndex) Rebuild(facts []types.Fact) {
	vectors := e.embedFacts(facts)
	vs := e.store()
	if vs != nil && vs.SaveVectors(e.model, vectors) == nil {
		vectors = nil
	}
	e.mu.Lock()
	e.mem = memVectors{}
	for id, v := range vectors {
		e.mem.put(id, v)
	}
	e.mu.Unlock()
	e.built.Store(true)
}

// Len returns the number of embedded facts.
func (e *EmbeddingIndex) Len() int {
	e.mu.RLock()
	n := len(e.mem.ids)
	vs := e.vstore
	e.mu.RUnlock()
	if vs != nil {
		if c, err := vs.CountVectors(e.model); err == nil {
			n += c
		}
	}
	return n
}

// memVectors is a brute-force vector set, for an index without a store and
// for vectors a store would not save.
type memVectors struct {
	ids   []types.FactID
	vecs  [][]float32
	norms []float32
	pos   map[types.FactID]int
}

func (m *memVectors) put(id types.FactID, v []float32) {
	if len(v) == 0 {
		return
	}
	if m.pos == nil {
		m.pos = map[types.FactID]int{}
	}
	var norm float32
	for _, x := range v {
		norm += x * x
	}
	if i, ok := m.pos[id]; ok {
		m.vecs[i], m.norms[i] = v, norm
		return
	}
	m.pos[id] = len(m.ids)
	m.ids = append(m.ids, id)
	m.vecs = append(m.vecs, v)
	m.norms = append(m.norms, norm)
}

func (m *memVectors) remove(id types.FactID) {
	i, ok := m.pos[id]
	if !ok {
		return
	}
	last := len(m.ids) - 1
	m.ids[i], m.vecs[i], m.norms[i] = m.ids[last], m.vecs[last], m.norms[last]
	m.pos[m.ids[i]] = i
	m.ids, m.vecs, m.norms = m.ids[:last], m.vecs[:last], m.norms[:last]
	delete(m.pos, id)
}

// search offers every vector's cosine similarity to q (if positive) to top.
func (m *memVectors) search(q []float32, top *topK) {
	var qnorm float32
	for _, x := range q {
		qnorm += x * x
	}
	if qnorm == 0 {
		return
	}
	for i, v := range m.vecs {
		if len(v) != len(q) || m.norms[i] == 0 {
			continue
		}
		var dot float32
		for j := range q {
			dot += q[j] * v[j]
		}
		sim := dot / float32(math.Sqrt(float64(qnorm))*math.Sqrt(float64(m.norms[i])))
		if sim > 0 {
			top.offer(types.ScoredFact{FactID: m.ids[i], Score: float64(sim)})
		}
	}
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
