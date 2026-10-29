package index

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func makeEmbFact(id, content string) types.Fact {
	return types.Fact{
		ID:        types.FactID(id),
		Content:   content,
		Source:    types.SourceUser,
		Timestamp: time.Now(),
	}
}

type staticFactSource struct{ facts []types.Fact }

func (s *staticFactSource) All() ([]types.Fact, error) { return s.facts, nil }

func TestEmbeddingIndex_BuildAndQuery(t *testing.T) {
	e := NewEmbeddingIndex(&llm.MockEmbedder{})

	facts := []types.Fact{
		makeEmbFact("a", "golang programming language"),
		makeEmbFact("b", "python machine learning"),
		makeEmbFact("c", "golang goroutines channels"),
	}

	src := &staticFactSource{facts: facts}
	if err := e.BuildFrom(src); err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	if !e.IsBuilt() {
		t.Fatal("expected index to be built")
	}
	if e.Len() != 3 {
		t.Fatalf("expected Len=3, got %d", e.Len())
	}

	// Query for golang — facts a and c should rank above b
	results := e.Query("golang channels", 3)
	if len(results) == 0 {
		t.Fatal("expected results")
	}
	// The top result should be c ("golang goroutines channels") since it shares
	// more characters with the query than b ("python machine learning").
	topID := string(results[0].FactID)
	if topID == "b" {
		t.Errorf("expected 'a' or 'c' at top, got 'b'")
	}
}

func TestEmbeddingIndex_AddRemove(t *testing.T) {
	e := NewEmbeddingIndex(&llm.MockEmbedder{})

	src := &staticFactSource{facts: []types.Fact{makeEmbFact("a", "hello world")}}
	if err := e.BuildFrom(src); err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}

	// Add a new fact after build
	e.Add(makeEmbFact("b", "goodbye world"))
	if e.Len() != 2 {
		t.Fatalf("expected Len=2 after Add, got %d", e.Len())
	}

	// Remove a fact
	e.Remove("a")
	if e.Len() != 1 {
		t.Fatalf("expected Len=1 after Remove, got %d", e.Len())
	}

	results := e.Query("goodbye", 5)
	for _, r := range results {
		if r.FactID == "a" {
			t.Error("removed fact 'a' still appears in results")
		}
	}
}

func TestEmbeddingIndex_LazyBuild(t *testing.T) {
	e := NewEmbeddingIndex(&llm.MockEmbedder{})

	// Add before build — should be a no-op
	e.Add(makeEmbFact("x", "should be ignored"))
	if e.Len() != 0 {
		t.Errorf("expected Len=0 before build, got %d", e.Len())
	}

	// Query before build — should return nil
	if results := e.Query("anything", 5); results != nil {
		t.Errorf("expected nil results before build, got %v", results)
	}

	// Build, then verify Add during build doesn't duplicate
	src := &staticFactSource{facts: []types.Fact{makeEmbFact("a", "after build")}}
	if err := e.BuildFrom(src); err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	if e.Len() != 1 {
		t.Fatalf("expected Len=1 after build, got %d", e.Len())
	}
}

func TestCosine32(t *testing.T) {
	a := []float32{1, 0, 0}
	b := []float32{0, 1, 0}
	c := []float32{1, 0, 0}

	if sim := cosine32(a, b); sim != 0 {
		t.Errorf("orthogonal vectors: expected 0, got %f", sim)
	}
	if sim := cosine32(a, c); sim != 1.0 {
		t.Errorf("identical vectors: expected 1.0, got %f", sim)
	}
	if sim := cosine32(nil, nil); sim != 0 {
		t.Error("nil vectors should return 0")
	}
}

func TestEmbeddingIndex_QueryWhereRestrictsBeforeLimit(t *testing.T) {
	e := NewEmbeddingIndex(&llm.MockEmbedder{})
	if err := e.BuildFrom(&staticFactSource{facts: []types.Fact{
		makeEmbFact("a", "golang channels"),
		makeEmbFact("b", "golang goroutines channels"),
		makeEmbFact("c", "python machine learning"),
	}}); err != nil {
		t.Fatal(err)
	}
	all := e.Query("golang channels", 0)
	got := e.QueryWhere("golang channels", 1, func(id types.FactID) bool { return id == "c" })
	if len(got) > 1 || (len(got) == 1 && got[0].FactID != "c") {
		t.Fatalf("QueryWhere(keep c) = %+v, want only c", got)
	}
	inAll := false
	for _, r := range all {
		if r.FactID == "c" {
			inAll = true
		}
	}
	if inAll && len(got) != 1 {
		t.Fatalf("c scores in the unrestricted query but QueryWhere dropped it: %+v", got)
	}
}
