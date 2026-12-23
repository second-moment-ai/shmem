package index

import (
	"bytes"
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
