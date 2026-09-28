package index

import (
	"fmt"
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
		c.embedded++
	}
	return out, nil
}

// fakeVectorStore is an in-memory VectorStore for testing the persistence
// contract without a real SQLite store.
type fakeVectorStore struct {
	data map[string]map[types.FactID][]float32 // model -> id -> vec
}

func newFakeVectorStore() *fakeVectorStore {
	return &fakeVectorStore{data: map[string]map[types.FactID][]float32{}}
}
func (f *fakeVectorStore) LoadVectors(model string) (map[types.FactID][]float32, error) {
	out := map[types.FactID][]float32{}
	for id, v := range f.data[model] {
		out[id] = v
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
func (f *fakeVectorStore) DeleteVector(model string, id types.FactID) error {
	delete(f.data[model], id)
	return nil
}

func TestEmbeddingIndex_PersistAcrossReload(t *testing.T) {
	vs := newFakeVectorStore()
	facts := []types.Fact{
		makeEmbFact("a", "gardening tips for spring"),
		makeEmbFact("b", "quantum physics lecture"),
		makeEmbFact("c", "cooking pasta recipe"),
	}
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
	if e2.Len() != 3 {
		t.Errorf("reloaded index should have 3 vectors, got %d", e2.Len())
	}
}

func TestEmbeddingIndex_IncrementalDelta(t *testing.T) {
	vs := newFakeVectorStore()
	base := []types.Fact{makeEmbFact("a", "one"), makeEmbFact("b", "two")}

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
	vs := newFakeVectorStore()
	// maxLen below MaxEmbedContentBytes so even the truncated giant still
	// exceeds the "context window" and must be skipped, not crash the build.
	emb := &countingEmbedder{maxLen: 100}
	huge := makeEmbFact("big", string(make([]byte, MaxEmbedContentBytes*2)))
	facts := []types.Fact{
		makeEmbFact("a", "short ok"),
		huge,
		makeEmbFact("b", "also short"),
	}
	e := NewPersistentEmbeddingIndex(emb, vs)
	if err := e.BuildFrom(&staticFactSource{facts: facts}); err != nil {
		t.Fatalf("build must not error on oversized fact: %v", err)
	}
	// Two short facts indexed; the oversized one skipped.
	if e.Len() != 2 {
		t.Errorf("expected 2 vectors (oversized skipped), got %d", e.Len())
	}
	if _, ok := e.vectors["big"]; ok {
		t.Error("oversized fact should have been skipped, but was indexed")
	}
}
