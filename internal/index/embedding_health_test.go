package index

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// A query the embedder can't embed leaves recall keyword-only: the failure
// is recorded for the surfaces that report embedding health and warned
// once, and the next query that embeds clears it.
func TestEmbeddingIndex_QueryFailureIsRecorded(t *testing.T) {
	var buf bytes.Buffer
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })

	vs := newFakeVectorStore(manyFacts(3)...)
	emb := &downEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	llm.RecordEmbedResult(e.ModelID(), nil)
	t.Cleanup(func() { llm.RecordEmbedResult(e.ModelID(), nil) })
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}

	emb.down = true
	if got := e.QueryWindow("anything", 3, time.Time{}, time.Time{}); got != nil {
		t.Fatalf("query with a failing embedder returned %v", got)
	}
	e.QueryWindow("again", 3, time.Time{}, time.Time{})
	if err := llm.LastEmbedFailure(e.ModelID()); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("recorded failure = %v, want the embedder's error", err)
	}
	if n := strings.Count(buf.String(), "warning [embedding]"); n != 1 || !strings.Contains(buf.String(), llm.KeywordOnly) {
		t.Errorf("want one keyword-only warning, got %d:\n%s", n, buf.String())
	}

	emb.down = false
	e.QueryWindow("recovered", 3, time.Time{}, time.Time{})
	if err := llm.LastEmbedFailure(e.ModelID()); err != nil {
		t.Errorf("a query that embeds should clear the failure, still %v", err)
	}
}

// probeDownEmbedder fails every call, the dimension probe included.
type probeDownEmbedder struct{ countingEmbedder }

func (probeDownEmbedder) Embed([]string) ([][]float32, error) {
	return nil, errors.New("connection refused")
}

// A pass records the embedder's own failure, not the store's: a locked
// database says nothing about whether embeddings work.
func TestEmbeddingIndex_PassRecordsOnlyEmbedderErrors(t *testing.T) {
	var buf bytes.Buffer
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })

	vs := newFakeVectorStore(manyFacts(3)...)
	vs.prepErr = errors.New("database is locked")
	e := NewPersistentEmbeddingIndex(&countingEmbedder{model: "pass-store-err"}, vs)
	t.Cleanup(func() { llm.RecordEmbedResult(e.ModelID(), nil) })
	e.pass(vs)
	if err := llm.LastEmbedFailure(e.ModelID()); err != nil {
		t.Errorf("store error recorded as an embedder failure: %v", err)
	}
	if !strings.Contains(buf.String(), "database is locked") {
		t.Errorf("store error not warned:\n%s", buf.String())
	}

	vs2 := newFakeVectorStore(manyFacts(3)...)
	e2 := NewPersistentEmbeddingIndex(&probeDownEmbedder{countingEmbedder{model: "pass-embed-err"}}, vs2)
	t.Cleanup(func() { llm.RecordEmbedResult(e2.ModelID(), nil) })
	e2.pass(vs2)
	if err := llm.LastEmbedFailure(e2.ModelID()); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("embedder failure not recorded: %v", err)
	}
}

// A long-running process warns at the start of each outage: after the
// embedder recovers, the same failure again is a new outage.
func TestEmbeddingIndex_SecondOutageWarnsAgain(t *testing.T) {
	var buf bytes.Buffer
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })

	vs := newFakeVectorStore(manyFacts(3)...)
	emb := &downEmbedder{}
	emb.model = "second-outage"
	e := NewPersistentEmbeddingIndex(emb, vs)
	t.Cleanup(func() { llm.RecordEmbedResult(e.ModelID(), nil) })
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for _, down := range []bool{true, true, false, true, true} {
		emb.down = down
		e.QueryWindow("anything", 3, time.Time{}, time.Time{})
	}
	if n := strings.Count(buf.String(), "warning [embedding]"); n != 2 {
		t.Errorf("want one warning per outage (2), got %d:\n%s", n, buf.String())
	}
}
