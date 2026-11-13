package store

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func addFactMeta(t *testing.T, s *FactStore, id, content string, ts time.Time, meta map[string]string) {
	t.Helper()
	if err := s.Add(types.Fact{ID: types.FactID(id), Content: content, Source: types.SourceLLM, Timestamp: ts, Metadata: meta}); err != nil {
		t.Fatalf("Add %s: %v", id, err)
	}
}

func sortedIDs(ids []types.FactID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	sort.Strings(out)
	return out
}

// seedMetaStore holds 50 facts with no metadata that match "deploy" strongly
// (the word repeated) and three tagged facts that match it once, so an
// unfiltered top-5 holds none of the tagged facts.
func seedMetaStore(t *testing.T) (*FactStore, time.Time) {
	t.Helper()
	s := openTestStore(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 50; i++ {
		addFactAt(t, s, fmt.Sprintf("noise-%02d", i), "deploy deploy deploy notes", base.Add(time.Duration(i)*time.Minute))
	}
	addFactMeta(t, s, "dev-t1", "the deploy step for the dev branch", base.Add(-3*time.Hour), map[string]string{"branch": "dev", "thread": "t1"})
	addFactMeta(t, s, "dev-t2", "a deploy question on another thread", base.Add(-2*time.Hour), map[string]string{"branch": "dev", "thread": "t2"})
	addFactMeta(t, s, "main-t1", "the deploy step for main", base.Add(-time.Hour), map[string]string{"branch": "main", "thread": "t1"})
	return s, base
}

// The filter applies inside the keyword search, before its limit, so the
// matching facts come back even though fifty others outrank them.
func TestKeywordSearchIn_MetaFilterAppliesBeforeLimit(t *testing.T) {
	s, _ := seedMetaStore(t)

	hits, err := s.KeywordSearchIn(`"deploy"`, 5, TimeWindow{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.ID == "dev-t1" || h.ID == "dev-t2" || h.ID == "main-t1" {
			t.Fatalf("precondition: tagged fact %s ranked in the unfiltered top 5", h.ID)
		}
	}

	cases := []struct {
		name string
		meta types.MetaFilter
		want []string
	}{
		{"one value", types.MetaFilter{"branch": {"dev"}}, []string{"dev-t1", "dev-t2"}},
		{"any of", types.MetaFilter{"thread": {"t1", "t2"}}, []string{"dev-t1", "dev-t2", "main-t1"}},
		{"keys ANDed", types.MetaFilter{"branch": {"dev"}, "thread": {"t1"}}, []string{"dev-t1"}},
		{"missing key", types.MetaFilter{"user": {"alice"}}, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hits, err := s.KeywordSearchIn(`"deploy"`, 5, TimeWindow{Meta: c.meta})
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]types.FactID, len(hits))
			for i, h := range hits {
				ids[i] = h.ID
			}
			if got := sortedIDs(ids); fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestKeywordSearchIn_MetaFilterWithTimeWindow(t *testing.T) {
	s, base := seedMetaStore(t)
	hits, err := s.KeywordSearchIn(`"deploy"`, 5, TimeWindow{
		Since: base.Add(-150 * time.Minute),
		Meta:  types.MetaFilter{"thread": {"t1", "t2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]types.FactID, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	if got, want := sortedIDs(ids), []string{"dev-t2", "main-t1"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestRecentIDs_MetaFilter(t *testing.T) {
	s, _ := seedMetaStore(t)
	ids, err := s.RecentIDs(TimeWindow{Meta: types.MetaFilter{"branch": {"dev"}}}, 5)
	if err != nil {
		t.Fatal(err)
	}
	// Newest first.
	if got, want := fmt.Sprint(ids), "[dev-t2 dev-t1]"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestMatchingMeta(t *testing.T) {
	s, _ := seedMetaStore(t)
	got, err := s.MatchingMeta([]types.FactID{"dev-t1", "dev-t2", "main-t1", "noise-00", "absent"},
		types.MetaFilter{"thread": {"t1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got["dev-t1"] || !got["main-t1"] {
		t.Errorf("got %v, want dev-t1 and main-t1", got)
	}
}

// A metadata filter takes the scan form of the vector search, restricted to
// matching rows, so the nearest matching vector wins over closer ones.
func TestNearestVectors_MetaFilter(t *testing.T) {
	s, _ := seedMetaStore(t)
	vecs := map[types.FactID][]float32{
		"dev-t1":  {0.2, 1},
		"dev-t2":  {1, 1},
		"main-t1": {1, 0.1},
	}
	for i := 0; i < 50; i++ {
		vecs[types.FactID(fmt.Sprintf("noise-%02d", i))] = []float32{1, 0}
	}
	if err := s.SaveVectors("m", vecs); err != nil {
		t.Fatal(err)
	}
	hits, err := s.NearestVectors("m", []float32{1, 0}, 2, time.Time{}, time.Time{}, types.MetaFilter{"branch": {"dev"}})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]types.FactID, len(hits))
	for i, h := range hits {
		ids[i] = h.FactID
	}
	if got, want := fmt.Sprint(ids), "[dev-t2 dev-t1]"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
