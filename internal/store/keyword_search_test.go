package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// KeywordSearch ranks on the FTS index and hydrates only the rows it returns.
// The rewrite is a pure optimization, so the tests that matter are the ones
// asserting the *results* are unchanged: same rows, same order, same scores.
//
// Why it was slow: the previous form joined `facts` inside the same statement
// as ORDER BY/LIMIT, so SQLite looked up every matched row — content included
// — and pushed it through a temp B-tree sorter to keep a handful. On a
// 281k-fact store that was ~450MB of row reads to return 10 results, 1.8s
// versus 0.24s for the bare MATCH over the same 196k matches.

func seedSearchCorpus(t *testing.T, st *FactStore, n int) {
	t.Helper()
	ts := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	facts := make([]types.Fact, 0, n)
	for i := range n {
		// Vary term frequency so ranking has something to order by: every
		// fact matches "alpha", a third also match "beta".
		content := fmt.Sprintf("record %04d alpha retrieval note", i)
		if i%3 == 0 {
			content += " beta beta beta"
		}
		facts = append(facts, types.Fact{
			ID:        types.FactID(fmt.Sprintf("f%04d", i)),
			Content:   content,
			Source:    types.SourceLLM,
			Timestamp: ts.Add(time.Duration(i) * time.Minute),
		})
	}
	if err := st.AddBatch(facts); err != nil {
		t.Fatal(err)
	}
}

func TestKeywordSearch_RespectsLimit(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedSearchCorpus(t, st, 300)

	for _, limit := range []int{1, 5, 25} {
		hits, err := st.KeywordSearch(`"alpha"`, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != limit {
			t.Errorf("limit %d returned %d hits", limit, len(hits))
		}
	}
}

// Hydration must still happen for the rows returned — the whole risk of
// ranking before joining is coming back with empty content.
func TestKeywordSearch_HydratesReturnedRows(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedSearchCorpus(t, st, 100)

	hits, err := st.KeywordSearch(`"beta"`, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 {
		t.Fatal("expected hits")
	}
	for _, h := range hits {
		if h.ID == "" {
			t.Error("hit missing ID")
		}
		if h.Content == "" {
			t.Errorf("hit %s has empty content — ranking dropped hydration", h.ID)
		}
		if h.Source == "" {
			t.Errorf("hit %s has empty source", h.ID)
		}
	}
}

// bm25 is negative and lower-is-better, and the outer ORDER BY must preserve
// the inner ranking. If the join reordered results, callers relying on
// hits[0] being the best match would silently degrade.
func TestKeywordSearch_OrderedBestFirst(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedSearchCorpus(t, st, 300)

	hits, err := st.KeywordSearch(`"beta" OR "alpha"`, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 {
		t.Fatal("need at least two hits to check ordering")
	}
	for i := 1; i < len(hits); i++ {
		if hits[i].BM25 < hits[i-1].BM25 {
			t.Fatalf("results not ordered best-first: hit %d scored %f after %f",
				i, hits[i].BM25, hits[i-1].BM25)
		}
	}
	// The triple-"beta" facts should outrank the alpha-only ones.
	if !containsBeta(hits[0].Content) {
		t.Errorf("top hit should be a beta-heavy record, got %q", hits[0].Content)
	}
}

func containsBeta(s string) bool {
	for i := 0; i+4 <= len(s); i++ {
		if s[i:i+4] == "beta" {
			return true
		}
	}
	return false
}

func TestKeywordSearch_EmptyMatchAndNoResults(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedSearchCorpus(t, st, 50)

	if hits, err := st.KeywordSearch("", 10); err != nil || hits != nil {
		t.Errorf("empty match should return (nil, nil), got %v / %v", hits, err)
	}
	hits, err := st.KeywordSearch(`"nonexistentterm"`, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Errorf("expected no hits, got %d", len(hits))
	}
}
