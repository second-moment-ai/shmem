package index

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

const embedBatchSize = 100

// dimensionProbe is the text embedded once per build to learn the
// embedder's vector size.
const dimensionProbe = "dimension probe"

// vecChunk is how many vectors one chunk of EmbeddingIndex.vecs holds.
const vecChunk = 4096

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
//
// Everything the build needs comes through it without reading every fact:
// which facts lack a vector, the content of just those, and the stored
// vectors with each fact's rowid (the key time windows are applied by).
type VectorStore interface {
	MissingVectorIDs(model string, afterRowID int64) ([]types.FactID, error)
	GetMany(ids []types.FactID) ([]types.Fact, error)
	SaveVectors(model string, vecs map[types.FactID][]float32) error
	// ForEachVector may reuse vec between calls; callers copy what they keep.
	ForEachVector(model string, afterRowID int64, fn func(rowid int64, id types.FactID, vec []float32)) error
	CountVectors(model string) (int, error)
	CountVisibleVectors(model string) (int, error)
	MaxRowID() (int64, error)
	FactIDAt(rowid int64) (types.FactID, bool, error)
	RowID(id types.FactID) (int64, bool, error)
	DeleteVector(model string, id types.FactID) error
}

// EmbeddingIndex is a dense-vector similarity index backed by a pluggable
// Embedder. Facts are embedded on BuildFrom, persisted via an optional
// VectorStore, and ranked at query time by cosine similarity.
//
// Build is lazy: the db package calls BuildFrom on the first Recall. With a
// VectorStore, BuildFrom embeds only facts that don't have a vector yet,
// saving each batch as it goes, then loads every stored vector. A reload
// costs a read of the vectors plus embedding of the delta, never a read of
// every fact. Add/Remove keep the store in sync incrementally.
//
// Vectors live in fixed-size chunks of contiguous rows, beside each fact's
// id, its rowid and the vector's squared norm, so a query is a linear scan
// with no per-vector allocation. Chunking means adding a vector never copies
// the ones already held: one flat slice would be reallocated, all of it,
// whenever an append outgrew its capacity, briefly holding two copies of
// the largest thing in the process.
type EmbeddingIndex struct {
	embedder llm.Embedder
	model    string
	// vstore and lockPath change on Rebind; read them under mu.
	vstore   VectorStore // optional; nil = in-memory only (no persistence)
	lockPath string      // cross-process lock held while embedding missing facts

	mu    sync.RWMutex
	dim   int
	ids   []types.FactID
	rids  []int64
	vecs  [][]float32 // chunks of vecChunk rows; see row
	norms []float32
	pos   map[types.FactID]int
	// expect sizes the id, rowid and norm slices on the first append of a
	// build, so loading n vectors doesn't grow them by doubling.
	expect int
	// nextRid numbers facts for an index without a VectorStore, which has
	// no rowids to offer.
	nextRid int64

	// Watermarks for Refresh. loadedRid is the highest rowid any load has
	// read, and loadedID the fact it held, so a reused rowid shows. scanRid
	// is how far the store has been searched for facts without a vector.
	// They are separate because Add appends a vector out of order: letting
	// it move either would skip whatever another process wrote below it.
	loadedRid int64
	loadedID  types.FactID
	scanRid   int64
	// memOnly holds vectors the store would not take, so a full reload can
	// put them back.
	memOnly map[types.FactID][]float32
	// refused holds facts whose stored vector is the wrong size and has not
	// been replaced, so the count check expects them in the store.
	refused map[types.FactID]struct{}

	// stale marks a built index whose store was reopened (see Rebind).
	stale     atomic.Bool
	refreshMu sync.Mutex
	// fullLoads counts loads of every stored vector, for tests.
	fullLoads int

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
		pos:      make(map[types.FactID]int),
		memOnly:  make(map[types.FactID][]float32),
		refused:  make(map[types.FactID]struct{}),
	}
}

// ModelID is the embedder's model id, which keys its stored vectors.
func (e *EmbeddingIndex) ModelID() string { return e.model }

// store returns the vector store, read under the lock Rebind writes it with.
func (e *EmbeddingIndex) store() VectorStore {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.vstore
}

// SetBuildLock names the lock file the build holds while it embeds missing
// facts, so concurrent processes opening the same store don't each embed
// the same backlog: the first embeds and saves, the rest wait and find
// nothing left to do. The model id is folded into the name, so builds for
// different models don't wait on each other.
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

// HasRowIDs reports whether the index knows each fact's store rowid, which
// a VectorStore provides. Without one, QueryWhere's rowid argument is a
// placeholder and callers must filter by fact id.
func (e *EmbeddingIndex) HasRowIDs() bool { return e.store() != nil }

// BuildFrom hydrates the index. With a VectorStore it embeds only facts that
// don't have a vector yet and loads the rest from the store, never reading
// src; without one it embeds every fact in src. Safe to call from many
// goroutines (sync.Once).
func (e *EmbeddingIndex) BuildFrom(src FactSource) error {
	e.buildOnce.Do(func() {
		if e.vstore == nil {
			facts, err := src.All()
			if err != nil {
				e.buildErr = fmt.Errorf("load facts for embedding index: %w", err)
				return
			}
			e.Rebuild(facts)
			return
		}
		vs := e.store()
		unsaved, err := e.embedMissing(vs)
		if err != nil {
			warn.Warnf("embedding", "embedding new facts failed, indexing what is stored: %v", err)
		}
		// The embedder decides the dimension, not the first stored row: a
		// model id that once stored vectors of another length would
		// otherwise fix the index at a size no query matches.
		dim := 0
		if probe, perr := e.embedder.Embed([]string{dimensionProbe}); perr == nil && len(probe) == 1 {
			dim = len(probe[0])
		}
		e.mu.Lock()
		e.reset()
		e.dim = dim
		wrongSize, err := e.loadLocked(vs, 0)
		e.mu.Unlock()
		if err != nil {
			warn.Warnf("embedding", "load persisted vectors failed: %v", err)
		}
		e.keep(vs, e.reembed(vs, wrongSize))
		e.keep(vs, unsaved)
		e.built.Store(true)
	})
	return e.buildErr
}

// embedMissing embeds and saves every fact above scanRid that has no vector
// for this model, a batch at a time, so an interrupted build keeps what it
// finished. It returns the vectors it embedded but could not save (a
// read-only store, or a failed write), for the caller to keep in memory.
// scanRid advances only when the pass completes.
func (e *EmbeddingIndex) embedMissing(vs VectorStore) (map[types.FactID][]float32, error) {
	unsaved := map[types.FactID][]float32{}
	e.mu.RLock()
	after, lockPath := e.scanRid, e.lockPath
	e.mu.RUnlock()
	top, err := vs.MaxRowID()
	if err != nil {
		return unsaved, err
	}
	missing, err := vs.MissingVectorIDs(e.model, after)
	if err != nil {
		return unsaved, err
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
		return unsaved, nil
	}
	if lockPath != "" {
		// Lock only when there is work, then look again: whoever held the
		// lock may have embedded it. A lock that can't be taken (say, a
		// read-only store directory) just means no coordination.
		if release, lerr := lockBuild(lockPath); lerr == nil {
			defer release()
			if missing, err = vs.MissingVectorIDs(e.model, after); err != nil {
				return unsaved, err
			}
		}
	}
	saveFailed := false
	for i := 0; i < len(missing); i += embedBatchSize {
		var facts []types.Fact
		if facts, err = vs.GetMany(missing[i:min(i+embedBatchSize, len(missing))]); err != nil {
			return unsaved, err
		}
		fresh := e.embedFacts(facts)
		if len(fresh) < len(facts) {
			incomplete = true
		}
		if len(fresh) == 0 {
			continue
		}
		if !saveFailed {
			if serr := vs.SaveVectors(e.model, fresh); serr == nil {
				continue
			} else {
				warn.Warnf("embedding", "persist new vectors failed (in-memory only this run): %v", serr)
			}
			saveFailed = true
		}
		for id, v := range fresh {
			unsaved[id] = v
		}
	}
	return unsaved, nil
}

// loadLocked appends every stored vector above afterRowID, advancing the
// load watermark past each one it reads, kept or not, and returns the ids
// whose stored vector is the wrong size. Caller holds e.mu.
func (e *EmbeddingIndex) loadLocked(vs VectorStore, afterRowID int64) ([]types.FactID, error) {
	if afterRowID == 0 {
		e.fullLoads++
		if n, err := vs.CountVectors(e.model); err == nil {
			e.expect = n
		}
	}
	var wrongSize []types.FactID
	err := vs.ForEachVector(e.model, afterRowID, func(rid int64, id types.FactID, vec []float32) {
		if rid >= e.loadedRid {
			e.loadedRid, e.loadedID = rid, id
		}
		if !e.appendLocked(id, rid, vec) {
			wrongSize = append(wrongSize, id)
			e.refused[id] = struct{}{}
		}
	})
	return wrongSize, err
}

// reembed embeds ids again (their stored vector is the wrong size) and saves
// them, returning the vectors the store would not take.
func (e *EmbeddingIndex) reembed(vs VectorStore, ids []types.FactID) map[types.FactID][]float32 {
	unsaved := map[types.FactID][]float32{}
	if len(ids) == 0 {
		return unsaved
	}
	facts, err := vs.GetMany(ids)
	if err != nil {
		return unsaved
	}
	fresh := e.embedFacts(facts)
	if err := vs.SaveVectors(e.model, fresh); err != nil {
		warn.Warnf("embedding", "persist re-embedded vectors failed (in-memory only this run): %v", err)
		return fresh
	}
	e.mu.Lock()
	for _, f := range facts {
		if v, ok := fresh[f.ID]; ok {
			if rid, found, rerr := vs.RowID(f.ID); rerr == nil && found {
				e.appendLocked(f.ID, rid, v)
			}
		}
	}
	e.mu.Unlock()
	return unsaved
}

// keep adds vectors the store would not take, remembering them so a full
// reload can restore them.
func (e *EmbeddingIndex) keep(vs VectorStore, vecs map[types.FactID][]float32) {
	for id, v := range vecs {
		rid, ok, err := vs.RowID(id)
		if err != nil || !ok {
			continue
		}
		e.mu.Lock()
		if e.appendLocked(id, rid, v) {
			e.memOnly[id] = v
		}
		e.mu.Unlock()
	}
}

// Rebind points a built index at a reopened handle on the same store and
// marks it stale, so the index survives a reopen instead of being rebuilt:
// the next Refresh reads only what changed. db.Cache reopens the store
// whenever a write lands, its own or another process's.
func (e *EmbeddingIndex) Rebind(vs VectorStore) {
	e.mu.Lock()
	e.vstore = vs
	e.mu.Unlock()
	e.stale.Store(true)
}

// NeedsRefresh reports whether Rebind left the index behind its store.
func (e *EmbeddingIndex) NeedsRefresh() bool { return e.stale.Load() }

// Refresh catches a rebound index up with its store. It embeds facts above
// the scan watermark that have no vector, loads vectors above the load
// watermark, and falls back to reloading every vector when the incremental
// view can't be trusted: the fact at the load watermark changed (SQLite
// reuses the top rowid after a delete), or the store holds a different
// number of loadable vectors than the index does (some other delete).
func (e *EmbeddingIndex) Refresh() {
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	if !e.stale.Load() {
		return
	}
	vs := e.store()
	unsaved, err := e.embedMissing(vs)
	if err != nil {
		warn.Warnf("embedding", "embedding new facts failed, indexing what is stored: %v", err)
	}

	e.mu.Lock()
	full := false
	if e.loadedRid > 0 {
		id, ok, ferr := vs.FactIDAt(e.loadedRid)
		full = ferr != nil || !ok || id != e.loadedID
	}
	var wrongSize []types.FactID
	if !full {
		wrongSize, err = e.loadLocked(vs, e.loadedRid)
		full = err != nil || !e.countMatchesLocked(vs)
	}
	if full {
		dim := e.dim
		e.reset()
		e.dim = dim
		if wrongSize, err = e.loadLocked(vs, 0); err != nil {
			warn.Warnf("embedding", "reload persisted vectors failed: %v", err)
		}
		for id, v := range e.memOnly {
			if rid, ok, rerr := vs.RowID(id); rerr == nil && ok {
				e.appendLocked(id, rid, v)
			}
		}
	}
	e.mu.Unlock()
	e.keep(vs, e.reembed(vs, wrongSize))
	e.keep(vs, unsaved)
	e.stale.Store(false)
}

// countMatchesLocked reports whether the store holds as many loadable vectors
// as the index got from it. The plain count is cheap; only when it disagrees
// is the count redone over vectors whose fact still exists, so an orphaned
// vector row doesn't force a full reload on every refresh. Caller holds e.mu.
func (e *EmbeddingIndex) countMatchesLocked(vs VectorStore) bool {
	want := len(e.ids) - len(e.memOnly) + len(e.refused)
	if n, err := vs.CountVectors(e.model); err == nil && n == want {
		return true
	}
	n, err := vs.CountVisibleVectors(e.model)
	return err == nil && n == want
}

// reset empties the index. Caller holds e.mu.
func (e *EmbeddingIndex) reset() {
	e.dim, e.ids, e.rids, e.vecs, e.norms, e.expect = 0, nil, nil, nil, nil, 0
	e.loadedRid, e.loadedID = 0, ""
	e.refused = make(map[types.FactID]struct{})
	e.pos = make(map[types.FactID]int)
}

// appendLocked adds or replaces one vector, reporting whether it did. Caller
// holds e.mu. A vector whose length differs from the index's is refused:
// one model, one dimension.
func (e *EmbeddingIndex) appendLocked(id types.FactID, rid int64, vec []float32) bool {
	if len(vec) == 0 {
		return false
	}
	if e.dim == 0 {
		e.dim = len(vec)
		if e.expect > len(e.ids) {
			e.ids = make([]types.FactID, 0, e.expect)
			e.rids = make([]int64, 0, e.expect)
			e.norms = make([]float32, 0, e.expect)
		}
	}
	if len(vec) != e.dim {
		return false
	}
	var norm float32
	for _, x := range vec {
		norm += x * x
	}
	if i, ok := e.pos[id]; ok {
		copy(e.row(i), vec)
		e.rids[i], e.norms[i] = rid, norm
		delete(e.refused, id)
		return true
	}
	e.pos[id] = len(e.ids)
	e.ids = append(e.ids, id)
	e.rids = append(e.rids, rid)
	if n := len(e.vecs); n == 0 || len(e.vecs[n-1]) == vecChunk*e.dim {
		e.vecs = append(e.vecs, make([]float32, 0, vecChunk*e.dim))
	}
	last := len(e.vecs) - 1
	e.vecs[last] = append(e.vecs[last], vec...)
	e.norms = append(e.norms, norm)
	delete(e.refused, id)
	return true
}

// row returns vector i. Caller holds e.mu.
func (e *EmbeddingIndex) row(i int) []float32 {
	c, o := e.vecs[i/vecChunk], (i%vecChunk)*e.dim
	return c[o : o+e.dim]
}

// removeLocked deletes one vector by moving the last row into its slot.
// Caller holds e.mu.
func (e *EmbeddingIndex) removeLocked(id types.FactID) {
	i, ok := e.pos[id]
	if !ok {
		return
	}
	last := len(e.ids) - 1
	if i != last {
		e.ids[i], e.rids[i], e.norms[i] = e.ids[last], e.rids[last], e.norms[last]
		copy(e.row(i), e.row(last))
		e.pos[e.ids[i]] = i
	}
	e.ids, e.rids, e.norms = e.ids[:last], e.rids[:last], e.norms[:last]
	tail := len(e.vecs) - 1
	e.vecs[tail] = e.vecs[tail][:len(e.vecs[tail])-e.dim]
	if len(e.vecs[tail]) == 0 {
		e.vecs = e.vecs[:tail]
	}
	delete(e.pos, id)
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
	rid := int64(0)
	vs := e.store()
	if vs != nil {
		if serr := vs.SaveVectors(e.model, map[types.FactID][]float32{fact.ID: embs[0]}); serr != nil {
			warn.Warnf("embedding", "persist vector for %s failed: %v", fact.ID, serr)
			e.keep(vs, map[types.FactID][]float32{fact.ID: embs[0]})
			return
		}
		r, ok, rerr := vs.RowID(fact.ID)
		if rerr != nil || !ok {
			return
		}
		rid = r
	}
	e.mu.Lock()
	if vs == nil {
		e.nextRid++
		rid = e.nextRid
	}
	e.appendLocked(fact.ID, rid, embs[0])
	e.mu.Unlock()
}

// Remove deletes a fact's vector from memory and the persistent store.
func (e *EmbeddingIndex) Remove(factID types.FactID) {
	e.mu.Lock()
	e.removeLocked(factID)
	delete(e.memOnly, factID)
	vs := e.vstore
	e.mu.Unlock()
	if vs != nil {
		_ = vs.DeleteVector(e.model, factID)
	}
}

// Query embeds the query and returns facts ranked by cosine similarity.
// Returns nil if the index hasn't been built or the embed call fails.
func (e *EmbeddingIndex) Query(query string, limit int) []types.ScoredFact {
	return e.QueryWhere(query, limit, nil)
}

// QueryWhere is Query over only the facts keep accepts (all of them when keep
// is nil), so limit applies after the restriction rather than before it.
// keep sees each fact's id and rowid; see HasRowIDs.
//
// With a limit, only the best limit facts are kept while scanning, so the
// cost is one pass over the vectors and no store-sized allocation or sort.
func (e *EmbeddingIndex) QueryWhere(query string, limit int, keep func(id types.FactID, rowid int64) bool) []types.ScoredFact {
	if !e.built.Load() {
		return nil
	}
	embs, err := e.embedder.Embed([]string{query})
	if err != nil || len(embs) == 0 {
		return nil
	}
	q := embs[0]

	e.mu.RLock()
	defer e.mu.RUnlock()
	if len(q) != e.dim || e.dim == 0 {
		return nil
	}
	var qnorm float32
	for _, x := range q {
		qnorm += x * x
	}
	if qnorm == 0 {
		return nil
	}

	top := newTopK(limit)
	for i := range e.ids {
		if keep != nil && !keep(e.ids[i], e.rids[i]) {
			continue
		}
		if e.norms[i] == 0 {
			continue
		}
		v := e.row(i)
		var dot float32
		for j := range q {
			dot += q[j] * v[j]
		}
		sim := dot / float32(math.Sqrt(float64(qnorm))*math.Sqrt(float64(e.norms[i])))
		if sim > 0 {
			top.offer(types.ScoredFact{FactID: e.ids[i], Score: float64(sim)})
		}
	}
	return top.sorted()
}

// Rebuild replaces the index contents from the given facts (embedding all of
// them fresh) and persists them. Marks built.
func (e *EmbeddingIndex) Rebuild(facts []types.Fact) {
	vectors := e.embedFacts(facts)
	if e.vstore != nil && len(vectors) > 0 {
		_ = e.vstore.SaveVectors(e.model, vectors)
	}
	e.mu.Lock()
	e.reset()
	for _, f := range facts {
		v, ok := vectors[f.ID]
		if !ok {
			continue
		}
		rid := int64(0)
		if e.vstore != nil {
			r, found, err := e.vstore.RowID(f.ID)
			if err != nil || !found {
				continue
			}
			rid = r
		} else {
			e.nextRid++
			rid = e.nextRid
		}
		e.appendLocked(f.ID, rid, v)
	}
	e.mu.Unlock()
	e.built.Store(true)
}

// Len returns the number of embedded facts.
func (e *EmbeddingIndex) Len() int {
	e.mu.RLock()
	n := len(e.ids)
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
