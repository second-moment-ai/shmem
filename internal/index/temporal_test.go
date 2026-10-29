package index

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func makeFact(id string, ts time.Time) types.Fact {
	return types.Fact{
		ID:        types.FactID(id),
		Content:   "content for " + id,
		Source:    types.SourceUser,
		Timestamp: ts,
	}
}

func TestTemporalIndex_QueryMostRecentFirst(t *testing.T) {
	idx := NewTemporalIndex()

	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Add(makeFact("f1", base))
	idx.Add(makeFact("f2", base.Add(1*time.Hour)))
	idx.Add(makeFact("f3", base.Add(2*time.Hour)))
	idx.Add(makeFact("f4", base.Add(3*time.Hour)))

	results := idx.Query("", 3)
	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}

	// Most recent first
	if results[0].FactID != "f4" {
		t.Errorf("expected f4 first (most recent), got %q", results[0].FactID)
	}
	if results[1].FactID != "f3" {
		t.Errorf("expected f3 second, got %q", results[1].FactID)
	}
	if results[2].FactID != "f2" {
		t.Errorf("expected f2 third, got %q", results[2].FactID)
	}

	// Recency scores should be decreasing
	for i := 1; i < len(results); i++ {
		if results[i].Score >= results[i-1].Score {
			t.Errorf("expected decreasing scores: %f >= %f at position %d",
				results[i].Score, results[i-1].Score, i)
		}
	}

	// First should have score 1.0
	if results[0].Score != 1.0 {
		t.Errorf("expected first score = 1.0, got %f", results[0].Score)
	}
}

func TestTemporalIndex_QueryAll(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Add(makeFact("f1", base))
	idx.Add(makeFact("f2", base.Add(1*time.Hour)))

	// limit=0 should return all
	results := idx.Query("", 0)
	if len(results) != 2 {
		t.Errorf("expected 2 results with limit=0, got %d", len(results))
	}
}

func TestTemporalIndex_GetContext(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		idx.Add(makeFact("f"+string(rune('0'+i)), base.Add(time.Duration(i)*time.Hour)))
	}

	// Get context around f5 with window 2
	context := idx.GetContext("f5", 2)
	if len(context) != 5 { // f3, f4, f5, f6, f7
		t.Fatalf("expected 5 facts in context, got %d: %v", len(context), context)
	}

	// Should be in chronological order
	expected := []types.FactID{"f3", "f4", "f5", "f6", "f7"}
	for i, id := range expected {
		if context[i] != id {
			t.Errorf("context[%d] = %q, want %q", i, context[i], id)
		}
	}
}

func TestTemporalIndex_GetContext_AtEdge(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Add(makeFact("f0", base))
	idx.Add(makeFact("f1", base.Add(1*time.Hour)))
	idx.Add(makeFact("f2", base.Add(2*time.Hour)))

	// Context at the beginning
	context := idx.GetContext("f0", 5)
	if len(context) != 3 { // can't go before f0
		t.Errorf("expected 3 facts (capped at start), got %d", len(context))
	}

	// Context at the end
	context = idx.GetContext("f2", 5)
	if len(context) != 3 { // can't go past f2
		t.Errorf("expected 3 facts (capped at end), got %d", len(context))
	}
}

func TestTemporalIndex_GetContext_NotFound(t *testing.T) {
	idx := NewTemporalIndex()
	context := idx.GetContext("nonexistent", 5)
	if context != nil {
		t.Errorf("expected nil for non-existing anchor, got %v", context)
	}
}

func TestTemporalIndex_AddRemoveUpdatesCorrectly(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Add(makeFact("f1", base))
	idx.Add(makeFact("f2", base.Add(time.Hour)))

	if idx.Len() != 2 {
		t.Errorf("expected len 2, got %d", idx.Len())
	}

	idx.Remove("f1")
	if idx.Len() != 1 {
		t.Errorf("expected len 1 after remove, got %d", idx.Len())
	}

	results := idx.Query("", 10)
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].FactID != "f2" {
		t.Errorf("expected f2, got %q", results[0].FactID)
	}
}

func TestTemporalIndex_Rebuild(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Add(makeFact("old", base))

	newFacts := []types.Fact{
		makeFact("new1", base.Add(time.Hour)),
		makeFact("new2", base.Add(2*time.Hour)),
	}
	idx.Rebuild(newFacts)

	if idx.Len() != 2 {
		t.Errorf("expected 2 after rebuild, got %d", idx.Len())
	}

	context := idx.GetContext("old", 5)
	if context != nil {
		t.Error("old fact should not exist after rebuild")
	}
}

func TestTemporalIndex_OldestNewest(t *testing.T) {
	idx := NewTemporalIndex()

	// Empty index
	if !idx.Oldest().IsZero() {
		t.Error("expected zero time for empty Oldest()")
	}
	if !idx.Newest().IsZero() {
		t.Error("expected zero time for empty Newest()")
	}

	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	idx.Add(makeFact("f1", base))
	idx.Add(makeFact("f2", base.Add(24*time.Hour)))
	idx.Add(makeFact("f3", base.Add(48*time.Hour)))

	if !idx.Oldest().Equal(base) {
		t.Errorf("Oldest() = %v, want %v", idx.Oldest(), base)
	}
	if !idx.Newest().Equal(base.Add(48 * time.Hour)) {
		t.Errorf("Newest() = %v, want %v", idx.Newest(), base.Add(48*time.Hour))
	}
}

func TestTemporalIndex_Empty(t *testing.T) {
	idx := NewTemporalIndex()
	results := idx.Query("", 10)
	if len(results) != 0 {
		t.Errorf("expected 0 results from empty index, got %d", len(results))
	}
}

func TestTemporalIndex_UnsortedInsertOrder(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	// Add in non-chronological order
	idx.Add(makeFact("f3", base.Add(2*time.Hour)))
	idx.Add(makeFact("f1", base))
	idx.Add(makeFact("f2", base.Add(time.Hour)))

	// Should still return most recent first
	results := idx.Query("", 10)
	if results[0].FactID != "f3" {
		t.Errorf("expected f3 first (most recent), got %q", results[0].FactID)
	}

	// GetContext should work correctly
	context := idx.GetContext("f2", 1)
	if len(context) != 3 { // f1, f2, f3
		t.Fatalf("expected 3 in context, got %d: %v", len(context), context)
	}
	if context[0] != "f1" || context[1] != "f2" || context[2] != "f3" {
		t.Errorf("expected [f1 f2 f3], got %v", context)
	}
}

// staticTimestampSource is a fake TimestampSource — the metadata-only
// counterpart to FactSource — used to verify BuildFrom without a real store.
type staticTimestampSource struct {
	ids        []types.FactID
	timestamps []time.Time
}

func (s *staticTimestampSource) AllTimestamps() ([]types.FactID, []time.Time, error) {
	return s.ids, s.timestamps, nil
}

func TestTemporalIndex_BuildFromTimestampSource(t *testing.T) {
	src := &staticTimestampSource{
		ids: []types.FactID{"f1", "f2", "f3"},
		timestamps: []time.Time{
			time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC), // out of order on purpose
			time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
		},
	}

	idx := NewTemporalIndex()
	if idx.IsBuilt() {
		t.Fatal("new index should not be built")
	}
	if err := idx.BuildFrom(src); err != nil {
		t.Fatalf("BuildFrom: %v", err)
	}
	if !idx.IsBuilt() {
		t.Fatal("expected IsBuilt() true after BuildFrom")
	}
	if idx.Len() != 3 {
		t.Fatalf("expected 3 facts, got %d", idx.Len())
	}

	// Most recent first: f1 (Jan 3), then f3 (Jan 2), then f2 (Jan 1).
	results := idx.Query("", 10)
	want := []types.FactID{"f1", "f3", "f2"}
	if len(results) != len(want) {
		t.Fatalf("expected %d results, got %d", len(want), len(results))
	}
	for i, r := range results {
		if r.FactID != want[i] {
			t.Errorf("result[%d] = %q, want %q", i, r.FactID, want[i])
		}
	}
}

func TestTemporalIndex_BuildFromRunsOnce(t *testing.T) {
	src := &staticTimestampSource{
		ids:        []types.FactID{"f1"},
		timestamps: []time.Time{time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	idx := NewTemporalIndex()
	if err := idx.BuildFrom(src); err != nil {
		t.Fatalf("first BuildFrom: %v", err)
	}

	// A second source with different data should be ignored — BuildFrom is
	// sync.Once-gated, matching the lazy-build contract (db package calls it
	// on every first-Recall check but only the first hydration should count).
	src2 := &staticTimestampSource{
		ids:        []types.FactID{"f1", "f2"},
		timestamps: []time.Time{time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
	}
	if err := idx.BuildFrom(src2); err != nil {
		t.Fatalf("second BuildFrom: %v", err)
	}
	if idx.Len() != 1 {
		t.Errorf("expected BuildFrom to run only once (Len=1), got Len=%d", idx.Len())
	}
}

func TestTemporalIndex_QueryWindowAndTimestamp(t *testing.T) {
	idx := NewTemporalIndex()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"f1", "f2", "f3", "f4", "f5"} {
		idx.Add(makeFact(id, base.Add(time.Duration(i)*time.Hour)))
	}

	// Inclusive at both ends; most recent first; limit applies in-window.
	got := idx.QueryWindow(2, base.Add(1*time.Hour), base.Add(3*time.Hour))
	if len(got) != 2 || got[0].FactID != "f4" || got[1].FactID != "f3" {
		t.Fatalf("QueryWindow(2, f2..f4) = %+v, want [f4 f3]", got)
	}
	if got := idx.QueryWindow(0, base.Add(10*time.Hour), time.Time{}); got != nil {
		t.Fatalf("window past every fact = %+v, want nil", got)
	}

	if ts, ok := idx.Timestamp("f3"); !ok || !ts.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("Timestamp(f3) = %v, %v", ts, ok)
	}
	if _, ok := idx.Timestamp("nope"); ok {
		t.Fatal("Timestamp of an unknown fact reported ok")
	}
}
