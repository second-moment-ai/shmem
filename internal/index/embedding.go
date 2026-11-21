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
	NearestVectors(model string, q []float32, k int, since, before time.Time, meta types.MetaFilter) ([]types.ScoredFact, error)
	CountVectors(model string) (int, error)
	// ReadOnly reports a store this process can't write. Vectors embedded
	// for it are kept in memory, where they outlive the store handle.
	ReadOnly() bool
}

// EmbeddingIndex ranks facts by the cosine similarity of their embedding to
// the query's.
//
// With a VectorStore, the store holds the vectors and runs the search, so
// building the index loads nothing: BuildFrom embeds the facts that have no
// vector yet (a batch at a time, saving each), and later calls embed only
// facts added since. Without one (tests, throwaway stores) vectors are kept
// in memory and searched by brute force. Vectors a store refuses to save
// (a failed write, or a read-only store) are kept in memory too, and
// searched alongside it.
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
	// prepared is the store handle prepare last readied; dim is the
	// embedder's vector size, learned once.
	prepared VectorStore
	dim      int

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
		if err := e.embedMissing(vs); err != nil {
			warn.Warnf("embedding", "embedding new facts failed, searching what is stored: %v", err)
		}
		e.built.Store(true)
	})
	return e.buildErr
}

// prepare readies vs's vector table for this model, once per store handle.
// The embedder decides the dimension (one probe, the first time). Vectors
// stored under this model id at another size can't be searched with its
// queries, so they are dropped and their facts embedded again. Preparing
// the table takes over vectors an older store kept elsewhere; nothing may
// be judged missing before that finishes, or an upgraded store's vectors
// would all be embedded again, so a failure here stops the pass.
func (e *EmbeddingIndex) prepare(vs VectorStore) error {
	e.mu.RLock()
	done, dim := e.prepared == vs, e.dim
	e.mu.RUnlock()
	if done {
		return nil
	}
	if dim == 0 {
		probe, err := e.embedder.Embed([]string{dimensionProbe})
		if err != nil {
			return fmt.Errorf("probe embedder: %w", err)
		}
		if len(probe) != 1 || len(probe[0]) == 0 {
			return fmt.Errorf("probe embedder: no vector")
		}
		dim = len(probe[0])
	}
	if have, err := vs.VectorDim(e.model); err == nil && have != 0 && have != dim {
		warn.Warnf("embedding", "stored %s vectors have %d dimensions, the embedder makes %d: re-embedding", e.model, have, dim)
		if err := vs.ResetVectors(e.model); err != nil {
			return fmt.Errorf("drop stale vectors: %w", err)
		}
	}
	if err := vs.PrepareVectors(e.model, dim); err != nil {
		return fmt.Errorf("prepare vector table: %w", err)
	}
	e.mu.Lock()
	e.prepared, e.dim = vs, dim
	e.mu.Unlock()
	return nil
}

// embedMissing embeds and saves every fact above scanRid that has no vector
// for this model, a batch at a time, so an interrupted pass keeps what it
// finished. Vectors the store won't take are kept in memory.
func (e *EmbeddingIndex) embedMissing(vs VectorStore) (err error) {
	if err := e.prepare(vs); err != nil {
		return err
	}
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
	saveFailed := vs.ReadOnly()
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
		for _, f := range facts {
			if v, ok := fresh[f.ID]; ok {
				e.mem.put(f.ID, v, f.Timestamp)
			}
		}
		e.mu.Unlock()
	}
	return nil
}

// Rebind points a built index at a reopened handle on the same store and
// marks it stale, so the next Refresh readies the handle and embeds what
// was added meanwhile.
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
	if vs := e.store(); vs != nil && !vs.ReadOnly() {
		serr := vs.SaveVectors(e.model, map[types.FactID][]float32{fact.ID: embs[0]})
		if serr == nil {
			return
		}
		warn.Warnf("embedding", "persist vector for %s failed: %v", fact.ID, serr)
	}
	e.mu.Lock()
	e.mem.put(fact.ID, embs[0], fact.Timestamp)
	e.mu.Unlock()
}

// Remove forgets a fact's vector held in memory. A stored vector needs
// nothing: the store deletes it with the fact.
func (e *EmbeddingIndex) Remove(factID types.FactID) {
	e.mu.Lock()
	e.mem.remove(factID)
	e.mu.Unlock()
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
// exact window recheck.
func (e *EmbeddingIndex) QueryWindow(query string, limit int, since, before time.Time) []types.ScoredFact {
	return e.QueryFiltered(query, limit, since, before, nil)
}

// QueryFiltered is QueryWindow further restricted, in the store's search, to
// facts whose metadata matches meta. Vectors held only in memory carry no
// metadata and are not filtered here; callers apply meta exactly afterwards.
func (e *EmbeddingIndex) QueryFiltered(query string, limit int, since, before time.Time, meta types.MetaFilter) []types.ScoredFact {
	return e.QueryScoped(query, limit, since, before, meta, nil)
}

// scopedVectorStore is a VectorStore that can also restrict a search to
// facts in a set of projects (store.FactStore.NearestVectorsScoped).
type scopedVectorStore interface {
	NearestVectorsScoped(model string, q []float32, k int, since, before time.Time, meta types.MetaFilter, projects []string) ([]types.ScoredFact, error)
}

// QueryScoped is QueryFiltered further restricted, when projects is
// non-nil, to facts with a membership in one of them, inside the store's
// search. A store that cannot restrict by project, and vectors held only in
// memory, are searched unrestricted; callers apply the scope exactly
// afterwards.
func (e *EmbeddingIndex) QueryScoped(query string, limit int, since, before time.Time, meta types.MetaFilter, projects []string) []types.ScoredFact {
	if !e.built.Load() {
		return nil
	}
	embs, err := e.embedder.Embed([]string{query})
	if err != nil || len(embs) == 0 {
		return nil
	}
	q := embs[0]

	top := newTopK(limit)
	// A fact can have a vector both in memory and in the store (say, saved
	// by another process after this one's save failed); it counts once.
	stored := map[types.FactID]bool{}
	if vs := e.store(); vs != nil {
		k := limit
		if k <= 0 { // no limit: every stored vector
			k, err = vs.CountVectors(e.model)
		}
		if err == nil && k > 0 {
			var hits []types.ScoredFact
			if svs, ok := vs.(scopedVectorStore); ok && projects != nil {
				hits, err = svs.NearestVectorsScoped(e.model, q, k, since, before, meta, projects)
			} else {
				hits, err = vs.NearestVectors(e.model, q, k, since, before, meta)
			}
			if err != nil {
				warn.Warnf("embedding", "vector search failed: %v", err)
			}
			for _, h := range hits {
				stored[h.FactID] = true
				top.offer(h)
			}
		}
	}
	e.mu.RLock()
	e.mem.search(q, top, since, before, stored)
	e.mu.RUnlock()
	return top.sorted()
}

// Rebuild replaces the index contents from the given facts, embedding all
// of them fresh, and marks it built. With a store the vectors are saved
// there; otherwise they are held in memory.
func (e *EmbeddingIndex) Rebuild(facts []types.Fact) {
	vectors := e.embedFacts(facts)
	vs := e.store()
	if vs != nil && !vs.ReadOnly() && vs.SaveVectors(e.model, vectors) == nil {
		vectors = nil
	}
	e.mu.Lock()
	e.mem = memVectors{}
	for _, f := range facts {
		if v, ok := vectors[f.ID]; ok {
			e.mem.put(f.ID, v, f.Timestamp)
		}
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
	times []time.Time
	pos   map[types.FactID]int
}

func (m *memVectors) put(id types.FactID, v []float32, ts time.Time) {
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
		m.vecs[i], m.norms[i], m.times[i] = v, norm, ts
		return
	}
	m.pos[id] = len(m.ids)
	m.ids = append(m.ids, id)
	m.vecs = append(m.vecs, v)
	m.norms = append(m.norms, norm)
	m.times = append(m.times, ts)
}

func (m *memVectors) remove(id types.FactID) {
	i, ok := m.pos[id]
	if !ok {
		return
	}
	last := len(m.ids) - 1
	m.ids[i], m.vecs[i], m.norms[i], m.times[i] = m.ids[last], m.vecs[last], m.norms[last], m.times[last]
	m.pos[m.ids[i]] = i
	m.ids, m.vecs, m.norms, m.times = m.ids[:last], m.vecs[:last], m.norms[:last], m.times[:last]
	delete(m.pos, id)
}

// search offers to top the cosine similarity to q (if positive) of every
// vector timestamped from since to before (a zero bound is open), except
// those in skip.
func (m *memVectors) search(q []float32, top *topK, since, before time.Time, skip map[types.FactID]bool) {
	var qnorm float32
	for _, x := range q {
		qnorm += x * x
	}
	if qnorm == 0 {
		return
	}
	for i, v := range m.vecs {
		if len(v) != len(q) || m.norms[i] == 0 || skip[m.ids[i]] {
			continue
		}
		if ts := m.times[i]; (!since.IsZero() && ts.Before(since)) || (!before.IsZero() && ts.After(before)) {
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
