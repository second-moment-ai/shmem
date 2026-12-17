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
	hits, err := s.NearestVectors("m", []float32{1, 0}, 2, time.Time{}, time.Time{}, types.MetaFilter{"branch": {"dev"}}, nil)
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

// A row whose metadata isn't valid JSON (an empty string, say) must not fail
// a filtered read: json_extract raises on it, so the filter guards it.
func TestMetaFilter_MalformedMetadataRowsDontMatch(t *testing.T) {
	s, _ := seedMetaStore(t)
	for i, raw := range []string{"", "not json"} {
		if _, err := s.db.Exec(`INSERT INTO facts (id, content, source, timestamp, metadata) VALUES (?, 'deploy broken row', 'llm', '2026-03-01T00:00:00Z', ?)`,
			fmt.Sprintf("bad-%d", i), raw); err != nil {
			t.Fatal(err)
		}
	}
	w := TimeWindow{Meta: types.MetaFilter{"branch": {"dev"}}}
	hits, err := s.KeywordSearchIn(`"deploy"`, 5, w)
	if err != nil {
		t.Fatalf("KeywordSearchIn: %v", err)
	}
	if len(hits) != 2 {
		t.Errorf("got %d hits, want the 2 dev facts", len(hits))
	}
	if _, err := s.RecentIDs(w, 5); err != nil {
		t.Errorf("RecentIDs: %v", err)
	}
	if _, err := s.MatchingMeta([]types.FactID{"bad-0", "bad-1", "dev-t1"}, w.Meta); err != nil {
		t.Errorf("MatchingMeta: %v", err)
	}
}

// The author sample applies the filter before spreading, so a thread of a
// few facts inside a long history still fills the sample.
func TestSampleByAuthor_MetaFilter(t *testing.T) {
	s := openTestStore(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 400; i++ {
		if err := s.Add(types.Fact{ID: types.FactID(fmt.Sprintf("f-%03d", i)), Content: "note", Source: types.SourceUser,
			Timestamp: base.Add(time.Duration(i) * time.Minute), CallerUser: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := s.Add(types.Fact{ID: types.FactID(fmt.Sprintf("t-%d", i)), Content: "thread note", Source: types.SourceUser,
			Timestamp: base.Add(time.Duration(i*100+50) * time.Minute), CallerUser: "alice",
			Metadata: map[string]string{"thread": "t1"}}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.SampleByAuthor(AuthorSample{Users: []string{"alice"}, N: 10, Meta: types.MetaFilter{"thread": {"t1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d facts, want the 3 in thread t1", len(got))
	}
	for _, f := range got {
		if f.Metadata["thread"] != "t1" {
			t.Errorf("sampled %s outside the thread", f.ID)
		}
	}
}

// FactsSinceMatching filters before the limit, so a page holds only matching
// facts and the cursor from its last fact pages through the matching set.
func TestFactsSinceMatching(t *testing.T) {
	s := openTestStore(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	// Untagged and other-thread facts interleave with the t1 facts, and
	// outnumber them, so an unfiltered page of 2 would hold none of t1.
	for i := 0; i < 12; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		switch i % 4 {
		case 3:
			addFactMeta(t, s, fmt.Sprintf("t1-%02d", i), "on thread one", ts, map[string]string{"thread": "t1"})
		case 2:
			addFactMeta(t, s, fmt.Sprintf("t2-%02d", i), "on thread two", ts, map[string]string{"thread": "t2"})
		default:
			addFactAt(t, s, fmt.Sprintf("none-%02d", i), "untagged", ts)
		}
	}
	filter := types.MetaFilter{"thread": {"t1"}}

	var got []string
	cursor := base.Add(-time.Minute)
	for page := 0; page < 10; page++ {
		facts, err := s.FactsSinceMatching(cursor, 2, "", filter)
		if err != nil {
			t.Fatal(err)
		}
		if len(facts) == 0 {
			break
		}
		for _, f := range facts {
			got = append(got, string(f.ID))
		}
		cursor = facts[len(facts)-1].Timestamp
	}
	want := []string{"t1-03", "t1-07", "t1-11"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("paged t1 facts = %v, want %v", got, want)
	}

	anyOf, err := s.FactsSinceMatching(base.Add(-time.Minute), 0, "", types.MetaFilter{"thread": {"t1", "t2"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(anyOf) != 6 {
		t.Errorf("t1 or t2: got %d facts, want 6", len(anyOf))
	}

	all, err := s.FactsSinceMatching(base.Add(-time.Minute), 0, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 12 {
		t.Errorf("no filter: got %d facts, want 12", len(all))
	}
}

// A page boundary inside one second, or among facts with identical
// timestamps, loses nothing: paging by the last fact's timestamp returns
// every fact exactly once.
func TestFactsSince_SameSecondPaging(t *testing.T) {
	s := openTestStore(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	want := map[string]bool{}
	for i := 0; i < 6; i++ { // six facts within one second
		id := fmt.Sprintf("sub-%d", i)
		addFactAt(t, s, id, "same second", base.Add(time.Duration(i)*100*time.Millisecond))
		want[id] = true
	}
	for i := 0; i < 3; i++ { // three with one identical timestamp
		id := fmt.Sprintf("tie-%d", i)
		addFactAt(t, s, id, "identical timestamp", base.Add(2*time.Second))
		want[id] = true
	}

	got := map[string]int{}
	cursor := base.Add(-time.Second)
	for page := 0; page < 20; page++ {
		facts, err := s.FactsSince(cursor, 2, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(facts) == 0 {
			break
		}
		for _, f := range facts {
			got[string(f.ID)]++
		}
		cursor = facts[len(facts)-1].Timestamp
	}
	for id := range want {
		if got[id] != 1 {
			t.Errorf("%s returned %d times, want 1", id, got[id])
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d distinct facts, want %d", len(got), len(want))
	}
}
