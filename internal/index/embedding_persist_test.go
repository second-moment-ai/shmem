package index

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// countingEmbedder wraps a deterministic embedding with a call counter and an
// optional per-input length limit (to simulate an embedder's context window).
type countingEmbedder struct {
	embedded int // total input texts embedded
	maxLen   int // 0 = no limit; else Embed errors if any text exceeds it
	model    string
}

func (c *countingEmbedder) ModelID() string {
	if c.model == "" {
		return "counting"
	}
	return c.model
}

func (c *countingEmbedder) Embed(texts []string) ([][]float32, error) {
	for _, t := range texts {
		if c.maxLen > 0 && len(t) > c.maxLen {
			return nil, fmt.Errorf("input length exceeds context length")
		}
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		vec := make([]float32, 8)
		for _, ch := range t {
			vec[int(ch)%8]++
		}
		out[i] = vec
		if t != dimensionProbe {
			c.embedded++
		}
	}
	return out, nil
}

// fakeVectorStore is an in-memory VectorStore for testing the persistence
// contract without a real SQLite store. facts plays the facts table: a
// fact's rowid is its position in it, plus one, and a deleted fact leaves a
// nil hole, so rowids stay put as they do in SQLite.
type fakeVectorStore struct {
	facts []*types.Fact
	data  map[string]map[types.FactID][]float32 // model -> id -> vec
	gets  int                                   // facts read through GetMany

	readOnly  bool  // SaveVectors fails, as on a store this process can't write
	saveFails int   // the next saveFails SaveVectors calls fail on a writable store
	prepares  int   // PrepareVectors calls
	prepErr   error // PrepareVectors fails with this
	// legacy plays an older store's vectors, which PrepareVectors takes over.
	legacy map[types.FactID][]float32

	since, before time.Time // the window NearestVectors last saw
}

func newFakeVectorStore(facts ...types.Fact) *fakeVectorStore {
	f := &fakeVectorStore{data: map[string]map[types.FactID][]float32{}}
	f.add(facts...)
	return f
}
func (f *fakeVectorStore) add(facts ...types.Fact) {
	for i := range facts {
		f.facts = append(f.facts, &facts[i])
	}
}

// deleteFact removes a fact and its vectors, as the facts delete trigger does.
// Deleting the newest fact frees its rowid for the next add, as SQLite does.
func (f *fakeVectorStore) deleteFact(id types.FactID) {
	for i, fact := range f.facts {
		if fact != nil && fact.ID == id {
			f.facts[i] = nil
		}
	}
	for len(f.facts) > 0 && f.facts[len(f.facts)-1] == nil {
		f.facts = f.facts[:len(f.facts)-1]
	}
	for _, m := range f.data {
		delete(m, id)
	}
}
func (f *fakeVectorStore) MissingVectorIDs(model string, after int64) ([]types.FactID, error) {
	var out []types.FactID
	for i, fact := range f.facts {
		if fact == nil || int64(i+1) <= after {
			continue
		}
		if _, ok := f.data[model][fact.ID]; !ok {
			out = append(out, fact.ID)
		}
	}
	return out, nil
}
func (f *fakeVectorStore) GetMany(ids []types.FactID) ([]types.Fact, error) {
	var out []types.Fact
	for _, id := range ids {
		for _, fact := range f.facts {
			if fact != nil && fact.ID == id {
				out = append(out, *fact)
				f.gets++
			}
		}
	}
	return out, nil
}
func (f *fakeVectorStore) SaveVectors(model string, vecs map[types.FactID][]float32) error {
	if f.readOnly {
		return fmt.Errorf("attempt to write a readonly database")
	}
	if f.saveFails > 0 {
		f.saveFails--
		return fmt.Errorf("database is locked")
	}
	if f.data[model] == nil {
		f.data[model] = map[types.FactID][]float32{}
	}
	for id, v := range vecs {
		f.data[model][id] = v
	}
	return nil
}
func (f *fakeVectorStore) CountVectors(model string) (int, error) { return len(f.data[model]), nil }
func (f *fakeVectorStore) MaxRowID() (int64, error)               { return int64(len(f.facts)), nil }
func (f *fakeVectorStore) ReadOnly() bool                         { return f.readOnly }
func (f *fakeVectorStore) VectorDim(model string) (int, error) {
	for _, v := range f.data[model] {
		return len(v), nil
	}
	return 0, nil
}
func (f *fakeVectorStore) PrepareVectors(model string, dim int) error {
	f.prepares++
	if f.prepErr != nil {
		return f.prepErr
	}
	if len(f.legacy) > 0 {
		_ = f.SaveVectors(model, f.legacy)
		f.legacy = nil
	}
	return nil
}
func (f *fakeVectorStore) ResetVectors(model string) error {
	delete(f.data, model)
	return nil
}

// NearestVectors ranks by cosine over every stored vector, recording the
// window it was asked for.
func (f *fakeVectorStore) NearestVectors(model string, q []float32, k int, since, before time.Time, _, _ types.MetaFilter) ([]types.ScoredFact, error) {
	f.since, f.before = since, before
	top := newTopK(k)
	for id, v := range f.data[model] {
		if sim := cosine32(q, v); sim > 0 {
			top.offer(types.ScoredFact{FactID: id, Score: float64(sim)})
		}
	}
	return top.sorted(), nil
}

func TestEmbeddingIndex_PersistAcrossReload(t *testing.T) {
	facts := []types.Fact{
		makeEmbFact("a", "gardening tips for spring"),
		makeEmbFact("b", "quantum physics lecture"),
		makeEmbFact("c", "cooking pasta recipe"),
	}
	vs := newFakeVectorStore(facts...)
	src := &staticFactSource{facts: facts}

	emb1 := &countingEmbedder{}
	e1 := NewPersistentEmbeddingIndex(emb1, vs)
	if err := e1.BuildFrom(src); err != nil {
		t.Fatalf("build 1: %v", err)
	}
	if emb1.embedded != 3 {
		t.Fatalf("first build should embed 3 facts, embedded %d", emb1.embedded)
	}

	// Reload: a fresh index over the SAME store must embed 0 (loads persisted).
	emb2 := &countingEmbedder{}
	e2 := NewPersistentEmbeddingIndex(emb2, vs)
	if err := e2.BuildFrom(src); err != nil {
		t.Fatalf("build 2: %v", err)
	}
	if emb2.embedded != 0 {
		t.Errorf("reload should re-embed 0 facts (persisted), embedded %d", emb2.embedded)
	}
	if vs.gets != 3 {
		t.Errorf("reload read %d facts' content, want only the 3 the first build embedded", vs.gets)
	}
	if e2.Len() != 3 {
		t.Errorf("reloaded index should have 3 vectors, got %d", e2.Len())
	}
}

func TestEmbeddingIndex_IncrementalDelta(t *testing.T) {
	base := []types.Fact{makeEmbFact("a", "one"), makeEmbFact("b", "two")}
	vs := newFakeVectorStore(base...)

	emb1 := &countingEmbedder{}
	e1 := NewPersistentEmbeddingIndex(emb1, vs)
	if err := e1.BuildFrom(&staticFactSource{facts: base}); err != nil {
		t.Fatalf("build 1: %v", err)
	}
	if emb1.embedded != 2 {
		t.Fatalf("expected 2 embedded, got %d", emb1.embedded)
	}

	// New index over base + 1 new fact: embeds ONLY the new one.
	grown := append(append([]types.Fact{}, base...), makeEmbFact("c", "three"))
	vs.add(makeEmbFact("c", "three"))
	emb2 := &countingEmbedder{}
	e2 := NewPersistentEmbeddingIndex(emb2, vs)
	if err := e2.BuildFrom(&staticFactSource{facts: grown}); err != nil {
		t.Fatalf("build 2: %v", err)
	}
	if emb2.embedded != 1 {
		t.Errorf("incremental build should embed only the 1 new fact, embedded %d", emb2.embedded)
	}
	if e2.Len() != 3 {
		t.Errorf("expected 3 vectors after incremental build, got %d", e2.Len())
	}
}

func TestEmbeddingIndex_OversizedFactSkippedNotCrash(t *testing.T) {
	// maxLen below MaxEmbedContentBytes so even the truncated giant still
	// exceeds the "context window" and must be skipped, not crash the build.
	emb := &countingEmbedder{maxLen: 100}
	huge := makeEmbFact("big", string(make([]byte, MaxEmbedContentBytes*2)))
	facts := []types.Fact{
		makeEmbFact("a", "short ok"),
		huge,
		makeEmbFact("b", "also short"),
	}
	vs := newFakeVectorStore(facts...)
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(&staticFactSource{facts: facts}); err != nil {
		t.Fatalf("build must not error on oversized fact: %v", err)
	}
	// Two short facts indexed; the oversized one skipped.
	if e.Len() != 2 {
		t.Errorf("expected 2 vectors (oversized skipped), got %d", e.Len())
	}
	if _, ok := vs.data["counting"]["big"]; ok {
		t.Error("oversized fact should have been skipped, but was indexed")
	}
}

// failAfterEmbedder embeds normally for its first ok calls, then fails every
// call, as an embedder that dies mid-build would.
type failAfterEmbedder struct {
	countingEmbedder
	ok, calls int
}

func (f *failAfterEmbedder) Embed(texts []string) ([][]float32, error) {
	f.calls++
	if f.calls > f.ok {
		return nil, fmt.Errorf("embedder gone")
	}
	return f.countingEmbedder.Embed(texts)
}

// A build that dies partway keeps every batch it finished, so the next one
// embeds only the rest instead of starting over.
func TestEmbeddingIndex_InterruptedBuildKeepsFinishedBatches(t *testing.T) {
	var facts []types.Fact
	for i := range 250 {
		facts = append(facts, makeEmbFact(fmt.Sprintf("f%03d", i), fmt.Sprintf("note %d", i)))
	}
	vs := newFakeVectorStore(facts...)

	dying := &failAfterEmbedder{ok: 3} // the dimension probe, then two batches
	if err := NewPersistentEmbeddingIndex(dying, vs).BuildFrom(nil); err != nil {
		t.Fatalf("build 1: %v", err)
	}
	if got := len(vs.data["counting"]); got != 2*embedBatchSize {
		t.Fatalf("after dying on batch 3, store holds %d vectors, want %d", got, 2*embedBatchSize)
	}

	emb := &countingEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatalf("build 2: %v", err)
	}
	if emb.embedded != 250-2*embedBatchSize {
		t.Errorf("second build embedded %d, want only the %d left", emb.embedded, 250-2*embedBatchSize)
	}
	if e.Len() != 250 {
		t.Errorf("index has %d vectors, want 250", e.Len())
	}
}

// Two indexes building over one store at once embed each fact once: the
// build lock makes the second wait and find nothing missing.
func TestEmbeddingIndex_ConcurrentBuildsEmbedOnce(t *testing.T) {
	var facts []types.Fact
	for i := range 300 {
		facts = append(facts, makeEmbFact(fmt.Sprintf("f%03d", i), fmt.Sprintf("note %d", i)))
	}
	vs := &lockedVectorStore{fakeVectorStore: newFakeVectorStore(facts...)}
	lock := t.TempDir() + "/embed.lock"

	embs := []*countingEmbedder{{}, {}}
	var wg sync.WaitGroup
	for _, emb := range embs {
		e := NewPersistentEmbeddingIndex(emb, vs)
		e.SetBuildLock(lock)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.BuildFrom(nil); err != nil {
				t.Errorf("build: %v", err)
			}
		}()
	}
	wg.Wait()
	if total := embs[0].embedded + embs[1].embedded; total != 300 {
		t.Errorf("two concurrent builds embedded %d facts in total, want 300", total)
	}
}

// lockedVectorStore serializes the fake's map access, as SQLite would.
type lockedVectorStore struct {
	mu sync.Mutex
	*fakeVectorStore
}

func (l *lockedVectorStore) MissingVectorIDs(m string, after int64) ([]types.FactID, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeVectorStore.MissingVectorIDs(m, after)
}
func (l *lockedVectorStore) GetMany(ids []types.FactID) ([]types.Fact, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeVectorStore.GetMany(ids)
}
func (l *lockedVectorStore) SaveVectors(m string, v map[types.FactID][]float32) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeVectorStore.SaveVectors(m, v)
}
func (l *lockedVectorStore) PrepareVectors(m string, dim int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeVectorStore.PrepareVectors(m, dim)
}
func (l *lockedVectorStore) VectorDim(m string) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeVectorStore.VectorDim(m)
}

// A rebound index catches up with what changed since its last pass: new
// facts are embedded, and facts another process embedded are left alone.
func TestEmbeddingIndex_RefreshReadsOnlyNewRows(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"), makeEmbFact("b", "two"))
	emb := &countingEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}

	// Another process adds a fact (no vector) and embeds one of its own.
	vs.add(makeEmbFact("c", "three"), makeEmbFact("d", "four"))
	_ = vs.SaveVectors("counting", map[types.FactID][]float32{"d": {1, 2, 3, 4, 5, 6, 7, 8}})
	vs.gets, emb.embedded = 0, 0

	e.Rebind(vs)
	if !e.NeedsRefresh() {
		t.Fatal("rebound index should need a refresh")
	}
	e.Refresh()
	if e.NeedsRefresh() {
		t.Fatal("refreshed index still needs a refresh")
	}
	if emb.embedded != 1 || vs.gets != 1 {
		t.Errorf("refresh embedded %d and read %d facts, want only c", emb.embedded, vs.gets)
	}
	if e.Len() != 4 {
		t.Errorf("after refresh: %d vectors, want 4", e.Len())
	}
}

// A refresh during an embedder outage can't embed the facts that have no
// vector. They must be retried by the next refresh, not passed by the scan
// watermark.
func TestEmbeddingIndex_RefreshRetriesFactsItCouldNotEmbed(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"))
	emb := &outageEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}

	vs.add(makeEmbFact("hook", "captured by another process"), makeEmbFact("other", "embedded elsewhere"))
	_ = vs.SaveVectors("counting", map[types.FactID][]float32{"other": {1, 2, 3, 4, 5, 6, 7, 8}})
	vs.add(makeEmbFact("mine", "added here"))
	emb.down = true
	e.Add(*vs.facts[3])
	e.Rebind(vs)
	e.Refresh()
	if _, ok := vs.data["counting"]["hook"]; ok {
		t.Fatal("hook was embedded while the embedder was down")
	}

	emb.down = false
	e.Rebind(vs)
	e.Refresh()
	if _, ok := vs.data["counting"]["hook"]; !ok {
		t.Fatal("the refresh after the outage did not retry the fact it couldn't embed")
	}
}

// outageEmbedder is countingEmbedder that fails every call while down.
type outageEmbedder struct {
	countingEmbedder
	down bool
}

func (o *outageEmbedder) Embed(texts []string) ([][]float32, error) {
	if o.down {
		return nil, fmt.Errorf("embedder unreachable")
	}
	return o.countingEmbedder.Embed(texts)
}

// saveFailingStore refuses every write, as a read-only store does.
type saveFailingStore struct{ *fakeVectorStore }

func (saveFailingStore) SaveVectors(string, map[types.FactID][]float32) error {
	return fmt.Errorf("attempt to write a readonly database")
}

// Vectors the store can't take are kept in memory for the process, so the
// facts still reach embedding recall.
func TestEmbeddingIndex_UnsavedVectorsStayInMemory(t *testing.T) {
	facts := []types.Fact{makeEmbFact("a", "one"), makeEmbFact("b", "two")}
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, saveFailingStore{newFakeVectorStore(facts...)})
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if e.Len() != 2 {
		t.Fatalf("index holds %d vectors after failed saves, want 2", e.Len())
	}
	if res := e.Query("one", 5); len(res) == 0 || res[0].FactID != "a" {
		t.Fatalf("query over unsaved vectors = %v, want a first", res)
	}
}

// Stored vectors of another length are dropped and their facts re-embedded:
// the embedder's queries can't search them.
func TestEmbeddingIndex_WrongSizeStoredVectorIsReembedded(t *testing.T) {
	facts := []types.Fact{makeEmbFact("a", "one"), makeEmbFact("b", "two")}
	vs := newFakeVectorStore(facts...)
	_ = vs.SaveVectors("counting", map[types.FactID][]float32{"a": {1, 2, 3}}) // embedder makes 8
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if e.Len() != 2 {
		t.Fatalf("index holds %d vectors, want 2", e.Len())
	}
	if got := len(vs.data["counting"]["a"]); got != 8 {
		t.Errorf("stored vector for a has length %d after rebuild, want 8", got)
	}
	if res := e.Query("one", 5); len(res) == 0 {
		t.Error("query returned nothing")
	}
}

func TestEmbeddingIndex_BuildLockIsPerModel(t *testing.T) {
	a := NewPersistentEmbeddingIndex(&countingEmbedder{model: "m1"}, newFakeVectorStore())
	b := NewPersistentEmbeddingIndex(&countingEmbedder{model: "m2"}, newFakeVectorStore())
	a.SetBuildLock("/tmp/x/embed.lock")
	b.SetBuildLock("/tmp/x/embed.lock")
	if a.lockPath == b.lockPath {
		t.Fatalf("two models share build lock %s", a.lockPath)
	}
}

// A time window reaches the store's search, so the limit applies inside it.
func TestEmbeddingIndex_QueryWindowPassesBoundsToStore(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"))
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	since, before := time.Unix(1000, 0), time.Unix(2000, 0)
	e.QueryWindow("one", 5, since, before)
	if !vs.since.Equal(since) || !vs.before.Equal(before) {
		t.Fatalf("store searched [%v, %v], want [%v, %v]", vs.since, vs.before, since, before)
	}
}

// An upgraded store's vectors are taken over before anything is judged
// missing, even when the first build couldn't reach the embedder to learn
// its dimension: nothing is embedded again.
func TestEmbeddingIndex_AdoptsBeforeListingMissing(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"), makeEmbFact("b", "two"))
	vs.legacy = map[types.FactID][]float32{"a": {1, 0, 0, 0, 0, 0, 0, 0}, "b": {0, 1, 0, 0, 0, 0, 0, 0}}
	emb := &outageEmbedder{down: true}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	emb.down = false
	e.Rebind(vs)
	e.Refresh()
	if vs.prepares != 1 {
		t.Errorf("PrepareVectors ran %d times, want 1", vs.prepares)
	}
	if emb.embedded != 0 {
		t.Errorf("embedded %d facts whose vectors were waiting to be taken over", emb.embedded)
	}
}

// If the store can't ready its table (say, another process holds the write
// lock while taking over old vectors), nothing is embedded: those facts
// would all look missing.
func TestEmbeddingIndex_PrepareFailureEmbedsNothing(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"), makeEmbFact("b", "two"))
	vs.prepErr = fmt.Errorf("database is locked")
	emb := &countingEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if emb.embedded != 0 || len(vs.data["counting"]) != 0 {
		t.Fatalf("embedded %d facts with the table not ready", emb.embedded)
	}
	vs.prepErr = nil
	e.Rebind(vs)
	e.Refresh()
	if emb.embedded != 2 {
		t.Errorf("after the store recovered, embedded %d facts, want 2", emb.embedded)
	}
}

// On a store this process can't write, what it embeds lives in memory, so
// a reopened handle (db.Cache reloads on every write) keeps it.
func TestEmbeddingIndex_ReadOnlyVectorsSurviveRebind(t *testing.T) {
	facts := []types.Fact{makeEmbFact("a", "gardening"), makeEmbFact("b", "physics")}
	vs := newFakeVectorStore(facts...)
	vs.readOnly = true
	emb := &countingEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	reopened := newFakeVectorStore(facts...)
	reopened.readOnly = true
	e.Rebind(reopened)
	e.Refresh()
	if emb.embedded != 2 {
		t.Errorf("embedded %d times, want 2 (no re-embedding after the reload)", emb.embedded)
	}
	if reopened.prepares != 1 {
		t.Errorf("reopened handle prepared %d times, want 1", reopened.prepares)
	}
	if res := e.Query("gardening", 5); len(res) == 0 || res[0].FactID != "a" {
		t.Fatalf("query after reload = %v, want a first", res)
	}
}

// A fact whose vector is both in memory and in the store counts once.
func TestEmbeddingIndex_VectorInMemoryAndStoreCountsOnce(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"), makeEmbFact("b", "two"))
	vs.readOnly = true
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	vs.readOnly = false // another process saves the same vectors
	q, _ := (&countingEmbedder{}).Embed([]string{"one", "two"})
	_ = vs.SaveVectors("counting", map[types.FactID][]float32{"a": q[0], "b": q[1]})
	res := e.Query("one", 5)
	seen := map[types.FactID]int{}
	for _, r := range res {
		seen[r.FactID]++
	}
	if seen["a"] != 1 || seen["b"] != 1 {
		t.Fatalf("results %v count a %d times, b %d times; want once each", res, seen["a"], seen["b"])
	}
}

// Vectors held in memory obey a time window like stored ones.
func TestEmbeddingIndex_MemoryVectorsObeyWindow(t *testing.T) {
	old, recent := makeEmbFact("old", "note"), makeEmbFact("recent", "note")
	old.Timestamp = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	recent.Timestamp = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	vs := newFakeVectorStore(old, recent)
	vs.readOnly = true
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	res := e.QueryWindow("note", 5, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Time{})
	if len(res) != 1 || res[0].FactID != "recent" {
		t.Fatalf("since 2026 = %v, want [recent]", res)
	}
	res = e.QueryWindow("note", 5, time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if len(res) != 1 || res[0].FactID != "old" {
		t.Fatalf("before 2026 = %v, want [old]", res)
	}
}
