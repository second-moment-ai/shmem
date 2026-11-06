package db

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// topicEmbedder puts any text containing one of the topic words on one axis
// and everything else on an orthogonal one, so only on-topic facts come back
// from the embedding index (cosine 0 is excluded). Several words stand in for
// synonyms: the embedder matches them, keyword scoring does not.
type topicEmbedder struct{ topic []string }

func (topicEmbedder) ModelID() string { return "test:topic" }

func (e topicEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = []float32{0, 1}
		for _, w := range strings.Fields(strings.ToLower(t)) {
			if slices.Contains(e.topic, w) {
				out[i] = []float32{1, 0}
			}
		}
	}
	return out, nil
}

func newFusionDB(t *testing.T, cfg MemoryConfig, topic ...string) *MemoryDB {
	t.Helper()
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	memDB.embeddingIndex = index.NewEmbeddingIndex(topicEmbedder{topic})
	t.Cleanup(func() { memDB.Close() })
	return memDB
}

func insertAt(t *testing.T, memDB *MemoryDB, content string, at time.Time) types.FactID {
	t.Helper()
	id, err := memDB.Insert(content, types.SourceUser, at, nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Without a keyword index, full scan seeds raw 0..1 relevance scores. Adding
// rank terms (~1/61) on top would let any partial keyword hit bury the best
// embedding match, so that path must stay on max.
func TestFallbackScoringKeepsEmbeddingMatchOnTop(t *testing.T) {
	cfg := DefaultMemoryConfig()
	cfg.EnableKeywordIndex = false
	memDB := newFusionDB(t, cfg, "bananas", "plantains")

	ts := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	semantic := insertAt(t, memDB, "I love plantains", ts)
	insertAt(t, memDB, "the fruit stand closed early", ts.Add(time.Hour))

	res, err := memDB.Recall("fruit basket bananas", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) == 0 || res.Facts[0].ID != semantic {
		t.Fatalf("embedding match should rank first, got %v", res.Facts)
	}
}

// Above the full-scan threshold, temporal expansion pulls in neighbours that
// no index returned. Under rrf they must land on the fused scale, below the
// anchor that pulled them in, not on a raw 0..1 relevance that outranks every
// real hit.
func TestTemporalExpansionStaysOnFusedScale(t *testing.T) {
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = 1
	memDB := newFusionDB(t, cfg, "parquet")

	ts := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	hit := insertAt(t, memDB, "we discuss parquet pushdown", ts)
	// "parquetfiles" is a substring match for ScoreRelevanceSimple but not
	// an FTS token match, and is off-topic for the embedder: only temporal
	// expansion can surface it.
	neighbour := insertAt(t, memDB, "notes on parquetfiles layout", ts.Add(time.Minute))
	for i := range 20 {
		insertAt(t, memDB, "unrelated filler entry", ts.Add(time.Duration(i+10)*time.Hour))
	}

	res, err := memDB.Recall("when did we discuss parquet", 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	pos := map[types.FactID]int{}
	for i, f := range res.Facts {
		pos[f.ID] = i
	}
	hp, okH := pos[hit]
	np, okN := pos[neighbour]
	if !okH {
		t.Fatalf("real hit missing from results: %v", res.Facts)
	}
	if okN && np < hp {
		t.Errorf("expanded neighbour ranked %d, above the hit at %d", np, hp)
	}
}

// Fusion follows the embedder: rrf when the embedding index contributed a
// ranking, max when it did not, and an explicit non-max mode always wins.
func TestScoreCombinationResolution(t *testing.T) {
	cases := []struct {
		configured    string
		haveEmbedding bool
		want          string
	}{
		{"", false, "max"},
		{"", true, "rrf"},
		{"max", false, "max"},
		{"max", true, "rrf"},
		{"rrf", false, "rrf"},
		{"sum", true, "sum"},
		{"weighted", true, "weighted"},
	}
	for _, c := range cases {
		if got := scoreCombination(c.configured, c.haveEmbedding); got != c.want {
			t.Errorf("scoreCombination(%q, %v) = %q, want %q", c.configured, c.haveEmbedding, got, c.want)
		}
	}
}

// Every existing db.json carries "max", written by Save when that was the
// default. Loading one must leave fusion automatic, or turning on an embedder
// would keep the fusion mode that discards it.
func TestLoadReadsLegacyMaxAsAutomatic(t *testing.T) {
	for _, tc := range []struct{ stored, want string }{
		{"max", ""},
		{"rrf", "rrf"},
		{"weighted", "weighted"},
	} {
		dir := t.TempDir()
		meta := `{"version":1,"config":{"score_combination":"` + tc.stored + `"}}`
		if err := os.WriteFile(filepath.Join(dir, "db.json"), []byte(meta), 0600); err != nil {
			t.Fatal(err)
		}
		memDB, err := Load(dir, llm.NewMockLLM())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := memDB.config.ScoreCombination; got != tc.want {
			t.Errorf("stored %q loaded as %q, want %q", tc.stored, got, tc.want)
		}
		memDB.Close()
	}
}

// A time window reaches the store's vector search: the only in-window
// on-topic fact, a synonym keyword search can't see, is found, and the many
// better-placed out-of-window matches are not returned.
func TestEmbeddingWindowSearchesInsideWindow(t *testing.T) {
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = 10 // index-backed path
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	memDB.embeddingIndex = index.NewPersistentEmbeddingIndex(topicEmbedder{[]string{"parquet", "columnar"}}, memDB.Store)

	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 50 {
		insertAt(t, memDB, "parquet note "+strings.Repeat("x ", i), old.Add(time.Duration(i)*time.Minute))
	}
	recent := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	want := insertAt(t, memDB, "columnar storage rollout", recent)
	insertAt(t, memDB, "lunch plans", recent.Add(time.Minute))

	res, err := memDB.Recall("parquet", 5, 0, RecallOptions{Since: recent.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) == 0 || res.Facts[0].ID != want {
		t.Fatalf("windowed recall = %v, want the in-window synonym %s first", res.Facts, want)
	}
	for _, f := range res.Facts {
		if f.Timestamp.Before(recent.Add(-time.Hour)) {
			t.Fatalf("returned out-of-window fact %s at %s", f.ID, f.Timestamp)
		}
	}
}

// A reloaded handle takes over the previous handle's built embedding index
// instead of building a new one, and still finds a fact another process
// wrote in between.
func TestAdoptIndexesCarriesEmbeddingIndexAcrossReload(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = 1
	emb := topicEmbedder{[]string{"parquet", "columnar"}}
	open := func() *MemoryDB {
		d, err := NewMemoryDB(dir, llm.NewMockLLM(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		d.embeddingIndex = index.NewPersistentEmbeddingIndex(emb, d.Store)
		return d
	}

	first := open()
	insertAt(t, first, "parquet notes", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if _, err := first.Recall("parquet", 5, 0); err != nil {
		t.Fatal(err)
	}
	built := first.embeddingIndex

	other := open() // another process: writes without building an index
	want := insertAt(t, other, "columnar storage rollout", time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	other.Close()

	second := open()
	second.adoptIndexes(first)
	first.Close()
	t.Cleanup(func() { second.Close() })
	if second.embeddingIndex != built {
		t.Fatal("reloaded handle built a new embedding index instead of adopting the old one")
	}
	res, err := second.Recall("parquet", 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range res.Facts {
		found = found || f.ID == want
	}
	if !found {
		t.Fatalf("adopted index missed the fact written in between: %v", res.Facts)
	}
	if built.Len() != 2 {
		t.Fatalf("adopted index holds %d vectors after refresh, want 2", built.Len())
	}
}

// A store from before vec tables keeps its vectors in `embeddings`. The
// first build takes them over instead of re-embedding every fact.
func TestEmbeddingBuildAdoptsLegacyVectors(t *testing.T) {
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = 1
	dir := t.TempDir()
	memDB, err := NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	emb := &countingTopicEmbedder{topicEmbedder: topicEmbedder{[]string{"parquet", "columnar"}}}
	var ids []types.FactID
	for i := range 20 {
		ids = append(ids, insertAt(t, memDB, fmt.Sprintf("parquet note %d", i), time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC)))
	}
	// Write the vectors the way stores before vec tables did.
	raw, err := sql.Open("sqlite", filepath.Join(dir, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		blob := make([]byte, 8)
		binary.LittleEndian.PutUint32(blob, math.Float32bits(1)) // on topic: {1, 0}
		if _, err := raw.Exec(`INSERT INTO embeddings (fact_id, model, vec) VALUES (?, ?, ?)`, string(id), emb.ModelID(), blob); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	memDB.embeddingIndex = index.NewPersistentEmbeddingIndex(emb, memDB.Store)
	if _, err := memDB.Recall("parquet", 5, 0); err != nil {
		t.Fatal(err)
	}
	if emb.embedded != 0 {
		t.Fatalf("build re-embedded %d facts that already had vectors", emb.embedded)
	}
	if n := memDB.embeddingIndex.Len(); n != 20 {
		t.Fatalf("index holds %d vectors, want the 20 adopted", n)
	}
}

// countingTopicEmbedder counts the texts it embeds, other than the build's
// dimension probe and recall queries.
type countingTopicEmbedder struct {
	topicEmbedder
	embedded int
}

func (c *countingTopicEmbedder) Embed(texts []string) ([][]float32, error) {
	for _, t := range texts {
		if t != "dimension probe" && t != "parquet" {
			c.embedded++
		}
	}
	return c.topicEmbedder.Embed(texts)
}
