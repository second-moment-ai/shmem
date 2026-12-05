package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestDefaultSemanticWeight(t *testing.T) {
	t.Setenv("SHMEM_EMBED_WEIGHT", "")
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "")
	cfg := DefaultMemoryConfig()
	if cfg.SemanticWeight != 0.2 {
		t.Errorf("default SemanticWeight = %v, want 0.2", cfg.SemanticWeight)
	}
	if cfg.KeywordWeight != 0.4 {
		t.Errorf("default KeywordWeight = %v, want 0.4 (the embedding weight was tuned against it)", cfg.KeywordWeight)
	}
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if got := memDB.indexWeight("embedding"); got != 0.2 {
		t.Errorf("indexWeight(embedding) = %v, want 0.2", got)
	}
}

// The 0.2 weight was measured with potion; an embedder someone configured
// before potion became the default keeps the 0.4 it had.
func TestSemanticWeightByProvider(t *testing.T) {
	t.Setenv("SHMEM_EMBED_WEIGHT", "")
	for _, tc := range []struct {
		model, provider string
		want            float64
	}{
		{"potion-retrieval-32M", "potion", DefaultSemanticWeight},
		{"nomic-embed-text", "ollama", ConfiguredSemanticWeight},
		{"text-embedding-3-small", "openai", ConfiguredSemanticWeight},
		{"off", "", DefaultSemanticWeight},
	} {
		t.Setenv("SHMEM_EMBED_MODEL", tc.model)
		t.Setenv("SHMEM_EMBED_PROVIDER", tc.provider)
		if got := DefaultMemoryConfig().SemanticWeight; got != tc.want {
			t.Errorf("%s/%s: SemanticWeight = %v, want %v", tc.provider, tc.model, got, tc.want)
		}
	}
	t.Setenv("SHMEM_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_WEIGHT", "0.25")
	if got := DefaultMemoryConfig().SemanticWeight; got != 0.25 {
		t.Errorf("SHMEM_EMBED_WEIGHT should override a configured embedder's weight, got %v", got)
	}
}

func TestSemanticWeightFromEnv(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "")
	for v, want := range map[string]float64{
		"0.4":  0.4,
		" 0.3": 0.3,
		"0":    DefaultSemanticWeight, // not positive
		"-1":   DefaultSemanticWeight,
		"abc":  DefaultSemanticWeight,
		"+Inf": DefaultSemanticWeight,
		"":     DefaultSemanticWeight,
	} {
		t.Setenv("SHMEM_EMBED_WEIGHT", v)
		if got := DefaultMemoryConfig().SemanticWeight; got != want {
			t.Errorf("SHMEM_EMBED_WEIGHT=%q: SemanticWeight = %v, want %v", v, got, want)
		}
	}
}

// downloadingEmbedder plays the default model before it has downloaded.
type downloadingEmbedder struct{ ready bool }

func (*downloadingEmbedder) ModelID() string { return "test:downloading" }
func (d *downloadingEmbedder) Embed(texts []string) ([][]float32, error) {
	if !d.ready {
		return nil, fmt.Errorf("%w: test", llm.ErrModelNotReady)
	}
	return topicEmbedder{[]string{"plantains"}}.Embed(texts)
}

// Writes and reads never fail on a model that isn't there yet: recall runs
// keyword-only, and once the model arrives the store is embedded and recall
// fuses the embedding ranking.
func TestRecallKeywordOnlyUntilModelArrives(t *testing.T) {
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	emb := &downloadingEmbedder{}
	memDB.embeddingIndex = index.NewPersistentEmbeddingIndex(emb, memDB.Store)
	memDB.embeddingIndex.SetPassBudget(RecallEmbedBudget)

	ts := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	kw := insertAt(t, memDB, "the fruit stand sells bananas", ts)
	sem := insertAt(t, memDB, "I love plantains", ts.Add(time.Hour))

	res, err := memDB.Recall("bananas", 5, 0)
	if err != nil {
		t.Fatalf("Recall() = %v with no model; must run keyword-only", err)
	}
	if len(res.Facts) == 0 || res.Facts[0].ID != kw {
		t.Fatalf("keyword-only recall should rank the keyword match first, got %v", res.Facts)
	}
	if _, err := memDB.Insert("another note", types.SourceUser, ts.Add(2*time.Hour), nil); err != nil {
		t.Fatalf("Insert() = %v with no model", err)
	}

	emb.ready = true
	// A missing model holds off retries for a minute; skip the wait.
	memDB.embeddingIndex.Refresh()
	if _, err := memDB.Recall("plantains", 5, 0); err != nil {
		t.Fatal(err)
	}
	n, err := memDB.Store.CountVectors(emb.ModelID())
	if err != nil || n != 3 {
		t.Fatalf("after the model arrived, %d facts have vectors (err %v), want 3", n, err)
	}
	res, err = memDB.Recall("fruit plantains", 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Facts {
		found = found || f.ID == sem
	}
	if !found {
		t.Errorf("embedding match missing after catch-up: %v", res.Facts)
	}
}

func TestBackfillEmbeddings(t *testing.T) {
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if n, err := memDB.BackfillEmbeddings(nil); err != nil || n != 0 {
		t.Fatalf("BackfillEmbeddings() with embeddings off = %d, %v; want a no-op", n, err)
	}

	memDB.embeddingIndex = index.NewPersistentEmbeddingIndex(topicEmbedder{[]string{"x"}}, memDB.Store)
	for i := range 250 {
		insertAt(t, memDB, fmt.Sprintf("note %d", i), time.Now())
	}
	n, err := memDB.BackfillEmbeddings(nil)
	if err != nil || n != 250 {
		t.Fatalf("BackfillEmbeddings() = %d, %v; want 250", n, err)
	}
	if got, _ := memDB.Store.CountVectors(memDB.EmbeddingModel()); got != 250 {
		t.Errorf("%d facts have vectors after backfill, want 250", got)
	}
}
