package index

import (
	"fmt"
	"sync"
	"testing"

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
	if f.data[model] == nil {
		f.data[model] = map[types.FactID][]float32{}
	}
	for id, v := range vecs {
		f.data[model][id] = v
	}
	return nil
}
func (f *fakeVectorStore) ForEachVector(model string, after int64, fn func(int64, types.FactID, []float32)) error {
	for id, v := range f.data[model] {
		if rid, ok, _ := f.RowID(id); ok && rid > after {
			fn(rid, id, v)
		}
	}
	return nil
}
func (f *fakeVectorStore) CountVectors(model string) (int, error) { return len(f.data[model]), nil }
func (f *fakeVectorStore) CountVisibleVectors(model string) (int, error) {
	n := 0
	for id := range f.data[model] {
		if _, ok, _ := f.RowID(id); ok {
			n++
		}
	}
	return n, nil
}
func (f *fakeVectorStore) MaxRowID() (int64, error) { return int64(len(f.facts)), nil }
func (f *fakeVectorStore) FactIDAt(rid int64) (types.FactID, bool, error) {
	if rid < 1 || rid > int64(len(f.facts)) || f.facts[rid-1] == nil {
		return "", false, nil
	}
	return f.facts[rid-1].ID, true, nil
}
func (f *fakeVectorStore) RowID(id types.FactID) (int64, bool, error) {
	for i, fact := range f.facts {
		if fact != nil && fact.ID == id {
			return int64(i + 1), true, nil
		}
	}
	return 0, false, nil
}
func (f *fakeVectorStore) DeleteVector(model string, id types.FactID) error {
	delete(f.data[model], id)
	return nil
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
	if _, ok := e.pos["big"]; ok {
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

	dying := &failAfterEmbedder{ok: 2}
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
func (l *lockedVectorStore) ForEachVector(m string, after int64, fn func(int64, types.FactID, []float32)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeVectorStore.ForEachVector(m, after, fn)
}

// A rebound index catches up with what changed since its last load: new
// facts are embedded, vectors another process saved are picked up, and the
// vectors it already holds are not read again.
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
	if e.Len() != 4 || e.fullLoads != 1 {
		t.Errorf("after refresh: %d vectors, %d full loads; want 4 and still 1", e.Len(), e.fullLoads)
	}
}

// A refresh during an embedder outage loads the newer vectors other
// processes saved but can't embed what has none. The facts it couldn't
// embed must be retried by the next refresh, not passed by a watermark that
// the loaded vectors (or this process's own Add) moved beyond them.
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
	if _, ok := e.pos["hook"]; ok {
		t.Fatal("hook was embedded while the embedder was down")
	}

	emb.down = false
	e.Rebind(vs)
	e.Refresh()
	if _, ok := e.pos["hook"]; !ok {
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

// SQLite reuses the top rowid after the newest fact is deleted. The index
// must notice instead of keeping the deleted fact and missing the new one.
func TestEmbeddingIndex_RefreshNoticesReusedRowID(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"), makeEmbFact("b", "two"))
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	vs.deleteFact("b")
	vs.add(makeEmbFact("c", "three")) // takes b's rowid
	_ = vs.SaveVectors("counting", map[types.FactID][]float32{"c": {1, 2, 3, 4, 5, 6, 7, 8}})

	e.Rebind(vs)
	e.Refresh()
	if _, ok := e.pos["b"]; ok {
		t.Error("index still serves the deleted fact")
	}
	if _, ok := e.pos["c"]; !ok {
		t.Error("index missed the fact that reused the rowid")
	}
}

// A delete below the top is caught by the count check; an orphaned vector
// row (its fact gone, the row left behind) must not force a full reload on
// every refresh.
func TestEmbeddingIndex_RefreshCountCheck(t *testing.T) {
	vs := newFakeVectorStore(makeEmbFact("a", "one"), makeEmbFact("b", "two"), makeEmbFact("c", "three"))
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}

	vs.deleteFact("a")
	e.Rebind(vs)
	e.Refresh()
	if _, ok := e.pos["a"]; ok || e.fullLoads != 2 {
		t.Fatalf("after deleting a: indexed=%v, full loads %d; want a gone after one reload", ok, e.fullLoads)
	}

	vs.data["counting"]["ghost"] = []float32{1, 2, 3, 4, 5, 6, 7, 8} // orphan
	for range 3 {
		e.Rebind(vs)
		e.Refresh()
	}
	if e.fullLoads != 2 {
		t.Errorf("an orphaned vector row caused %d more full reloads", e.fullLoads-2)
	}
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
}

// A stored vector of another length is re-embedded, not left to fix the
// index at a size the embedder's queries don't have.
func TestEmbeddingIndex_WrongSizeStoredVectorIsReembedded(t *testing.T) {
	facts := []types.Fact{makeEmbFact("a", "one"), makeEmbFact("b", "two")}
	vs := newFakeVectorStore(facts...)
	_ = vs.SaveVectors("counting", map[types.FactID][]float32{"a": {1, 2, 3}}) // embedder makes 8
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if e.Len() != 2 || e.dim != 8 {
		t.Fatalf("index holds %d vectors of dim %d, want 2 of dim 8", e.Len(), e.dim)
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
