package db_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func newTestDB(t *testing.T) *db.MemoryDB {
	t.Helper()
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	cfg.FullScanThreshold = 10000
	mdb, err := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatalf("NewMemoryDB: %v", err)
	}
	t.Cleanup(func() { mdb.Close() })
	return mdb
}

func TestInsertAndRecall(t *testing.T) {
	mdb := newTestDB(t)

	id, err := mdb.Insert("My favorite color is blue", types.SourceUser, time.Now(), nil)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id == "" {
		t.Fatal("expected non-empty fact ID")
	}

	_, err = mdb.Insert("I had pasta for dinner", types.SourceUser, time.Now(), nil)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}

	result, err := mdb.Recall("favorite color", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}

	if len(result.Facts) == 0 {
		t.Fatal("expected recall to return facts")
	}

	// Top result should mention color
	found := false
	for _, f := range result.Facts {
		if f.Content == "My favorite color is blue" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected to find the color fact in results")
	}
}

func TestDeleteFromDB(t *testing.T) {
	mdb := newTestDB(t)

	id, _ := mdb.Insert("Delete me", types.SourceUser, time.Now(), nil)
	mdb.Insert("Keep me", types.SourceUser, time.Now(), nil)

	deleted, err := mdb.Delete(id)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !deleted {
		t.Fatal("expected delete to return true")
	}

	n, _ := mdb.Len()
	if n != 1 {
		t.Fatalf("expected 1 fact after delete, got %d", n)
	}

	// Delete non-existent
	deleted, err = mdb.Delete("nonexistent")
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if deleted {
		t.Fatal("expected delete of non-existent to return false")
	}
}

func TestRecallFullScanMode(t *testing.T) {
	mdb := newTestDB(t)

	// Insert several facts below full_scan_threshold
	mdb.Insert("The sky is blue and beautiful", types.SourceUser, time.Now(), nil)
	mdb.Insert("I love eating sushi", types.SourceUser, time.Now(), nil)
	mdb.Insert("My cat is named Luna", types.SourceUser, time.Now(), nil)
	mdb.Insert("I work as a software engineer", types.SourceUser, time.Now(), nil)

	// Full-scan mode should return all facts with minimum scores
	result, err := mdb.Recall("blue sky", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) < 1 {
		t.Fatal("expected at least 1 fact in full-scan mode")
	}
}

func TestRecallWithMaxFacts(t *testing.T) {
	mdb := newTestDB(t)

	for i := 0; i < 10; i++ {
		mdb.Insert(fmt.Sprintf("Fact %d about topic alpha", i), types.SourceUser, time.Now(), nil)
	}

	result, err := mdb.Recall("alpha", 3, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) > 3 {
		t.Fatalf("expected at most 3 facts, got %d", len(result.Facts))
	}
}

func TestScoreCombinationMax(t *testing.T) {
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	cfg.ScoreCombination = "max"
	mdb, _ := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	defer mdb.Close()

	mdb.Insert("The cat sat on the mat", types.SourceUser, time.Now(), nil)
	mdb.Insert("Dogs love to play fetch", types.SourceUser, time.Now(), nil)

	result, err := mdb.Recall("cat", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) == 0 {
		t.Fatal("expected results")
	}
}

func TestScoreCombinationSum(t *testing.T) {
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	cfg.ScoreCombination = "sum"
	mdb, _ := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	defer mdb.Close()

	mdb.Insert("The cat sat on the mat", types.SourceUser, time.Now(), nil)
	result, err := mdb.Recall("cat", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) == 0 {
		t.Fatal("expected results with sum combination")
	}
}

func TestScoreCombinationWeighted(t *testing.T) {
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	cfg.ScoreCombination = "weighted"
	cfg.KeywordWeight = 0.5
	cfg.TemporalWeight = 0.2
	cfg.SemanticWeight = 0.3
	mdb, _ := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	defer mdb.Close()

	mdb.Insert("The cat sat on the mat", types.SourceUser, time.Now(), nil)
	result, err := mdb.Recall("cat", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) == 0 {
		t.Fatal("expected results with weighted combination")
	}
}

func TestTemporalExpansion(t *testing.T) {
	mdb := newTestDB(t)

	base := time.Date(2024, 6, 1, 10, 0, 0, 0, time.UTC)
	// Insert a sequence of events
	mdb.Insert("Meeting started", types.SourceUser, base, nil)
	mdb.Insert("Discussed project timeline", types.SourceUser, base.Add(1*time.Minute), nil)
	mdb.Insert("Agreed on deadline", types.SourceUser, base.Add(2*time.Minute), nil)
	mdb.Insert("Had lunch at the cafe", types.SourceUser, base.Add(3*time.Hour), nil)
	mdb.Insert("Worked on code review", types.SourceUser, base.Add(4*time.Hour), nil)

	// Temporal query should trigger expansion
	result, err := mdb.Recall("when did the meeting start", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) == 0 {
		t.Fatal("expected temporal expansion to return facts")
	}
}

func TestTokenBudgetRecall(t *testing.T) {
	mdb := newTestDB(t)

	// Insert facts of varying length
	mdb.Insert("Short fact", types.SourceUser, time.Now(), nil)
	mdb.Insert("This is a medium length fact about various interesting topics", types.SourceUser, time.Now(), nil)
	mdb.Insert("This is a very long fact that contains a lot of information about many different things and should take up more tokens than the shorter facts in this test", types.SourceUser, time.Now(), nil)

	// With a token budget, should not exceed it
	result, err := mdb.Recall("fact", 10, 20)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if result.TokenBudget != 20 {
		t.Fatalf("expected token budget 20, got %d", result.TokenBudget)
	}
	if result.TokensUsed > 20 {
		t.Fatalf("expected tokens used <= 20, got %d", result.TokensUsed)
	}
}

func TestSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	mdb, err := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	mdb.Insert("Fact alpha one", types.SourceUser, time.Now(), nil)
	mdb.Insert("Fact beta two", types.SourceLLM, time.Now(), nil)
	mdb.Insert("Fact gamma three", types.SourceUser, time.Now(), nil)

	if err := mdb.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	mdb.Close()

	// Load
	loaded, err := db.Load(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer loaded.Close()

	n, _ := loaded.Len()
	if n != 3 {
		t.Fatalf("expected 3 facts after load, got %d", n)
	}

	// Recall should work on loaded DB
	result, err := loaded.Recall("alpha", 10, 0)
	if err != nil {
		t.Fatalf("Recall on loaded: %v", err)
	}
	if len(result.Facts) == 0 {
		t.Fatal("expected recall on loaded DB to return facts")
	}
}

func TestOpenCreatesNewDB(t *testing.T) {
	dir := t.TempDir()
	mdb, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()

	n, _ := mdb.Len()
	if n != 0 {
		t.Fatalf("expected 0 facts in new DB, got %d", n)
	}
}

func TestOpenLoadsExistingDB(t *testing.T) {
	dir := t.TempDir()

	// Create and populate
	mdb, _ := db.NewMemoryDB(dir, llm.NewMockLLM(), db.DefaultMemoryConfig())
	mdb.Insert("Existing fact", types.SourceUser, time.Now(), nil)
	mdb.Save()
	mdb.Close()

	// Open should detect existing
	loaded, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()

	n, _ := loaded.Len()
	if n != 1 {
		t.Fatalf("expected 1 fact, got %d", n)
	}
}

func TestStats(t *testing.T) {
	mdb := newTestDB(t)

	mdb.Insert("Fact one", types.SourceUser, time.Now(), nil)
	id, _ := mdb.Insert("Fact two", types.SourceLLM, time.Now(), nil)
	mdb.Recall("fact", 10, 0)
	mdb.Delete(id)

	stats, err := mdb.Stats()
	if err != nil {
		t.Fatal(err)
	}

	if stats.FactCount != 1 {
		t.Fatalf("expected 1 fact, got %d", stats.FactCount)
	}
	if stats.Inserts != 2 {
		t.Fatalf("expected 2 inserts, got %d", stats.Inserts)
	}
	if stats.Deletes != 1 {
		t.Fatalf("expected 1 delete, got %d", stats.Deletes)
	}
	if stats.Recalls != 1 {
		t.Fatalf("expected 1 recall, got %d", stats.Recalls)
	}
}

func TestGetFact(t *testing.T) {
	mdb := newTestDB(t)

	id, _ := mdb.Insert("Find me", types.SourceUser, time.Now(), nil)

	fact, err := mdb.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if fact == nil {
		t.Fatal("expected fact, got nil")
	}
	if fact.Content != "Find me" {
		t.Fatalf("expected 'Find me', got %q", fact.Content)
	}

	// Non-existent
	fact, err = mdb.Get("nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	if fact != nil {
		t.Fatal("expected nil for non-existent fact")
	}
}

func TestDisabledIndexes(t *testing.T) {
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	cfg.EnableKeywordIndex = false
	cfg.EnableTemporalIndex = false

	mdb, err := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()

	mdb.Insert("Test with no indexes", types.SourceUser, time.Now(), nil)

	// Recall should still work (fallback to keyword scoring)
	result, err := mdb.Recall("test", 10, 0)
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	// With no indexes but facts present, fallback scoring should find something
	if len(result.Facts) == 0 {
		t.Fatal("expected fallback scoring to return facts")
	}
}

func TestRecallEmptyDB(t *testing.T) {
	mdb := newTestDB(t)
	result, err := mdb.Recall("anything", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Facts) != 0 {
		t.Fatalf("expected 0 facts from empty DB, got %d", len(result.Facts))
	}
}

func TestTemporalClassification(t *testing.T) {
	// These queries should trigger temporal expansion
	temporalQueries := []string{
		"when did we discuss the project",
		"what date was the meeting",
		"how long ago did we talk",
		"what was the first time we met",
		"the most recent conversation",
		"what order did events happen",
		"we talked yesterday",
	}

	// These queries should NOT trigger temporal expansion
	nonTemporalQueries := []string{
		"what is my favorite color",
		"tell me about the project",
		"who is the team lead",
	}

	mdb := newTestDB(t)
	mdb.Insert("Meeting on Monday", types.SourceUser, time.Now(), nil)
	mdb.Insert("Project discussion", types.SourceUser, time.Now(), nil)

	for _, q := range temporalQueries {
		result, err := mdb.Recall(q, 10, 0)
		if err != nil {
			t.Fatalf("Recall(%q): %v", q, err)
		}
		_ = result // Just verify no errors
	}

	for _, q := range nonTemporalQueries {
		result, err := mdb.Recall(q, 10, 0)
		if err != nil {
			t.Fatalf("Recall(%q): %v", q, err)
		}
		_ = result
	}
}

func TestMultiSourceInserts(t *testing.T) {
	mdb := newTestDB(t)

	mdb.Insert("[user] I like pizza", types.SourceUser, time.Now(), nil)
	mdb.Insert("[llm] You mentioned liking pizza", types.SourceLLM, time.Now(), nil)
	mdb.Insert("[tool] Pizza recipe lookup", types.SourceTool, time.Now(), nil)

	stats, err := mdb.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.FactCount != 3 {
		t.Fatalf("expected 3 facts, got %d", stats.FactCount)
	}
	if stats.SourceCounts[types.SourceUser] != 1 {
		t.Fatalf("expected 1 user fact, got %d", stats.SourceCounts[types.SourceUser])
	}
	if stats.SourceCounts[types.SourceLLM] != 1 {
		t.Fatalf("expected 1 llm fact, got %d", stats.SourceCounts[types.SourceLLM])
	}
	if stats.SourceCounts[types.SourceTool] != 1 {
		t.Fatalf("expected 1 tool fact, got %d", stats.SourceCounts[types.SourceTool])
	}
}

// Regression: when a time filter is set and the query term is so common
// that IDF score is uniform across all facts, the recent matches must
// still surface. Before the fix, the keyword index truncated to
// maxFacts*2 candidates (tie-broken by fact ID) BEFORE the time filter
// ran, so low-IDF queries returned an empty set within a recent window.
func TestRecallSinceFilterWithLowIDFTerm(t *testing.T) {
	dir := t.TempDir()
	cfg := db.DefaultMemoryConfig()
	cfg.FullScanThreshold = 50 // force the index-backed code path
	mdb, err := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatalf("NewMemoryDB: %v", err)
	}
	t.Cleanup(func() { mdb.Close() })

	old := time.Now().Add(-30 * 24 * time.Hour)
	recent := time.Now().Add(-5 * time.Minute)

	// 200 old facts all containing "shmem" — drives IDF for that term to ~0.
	for i := 0; i < 200; i++ {
		_, err := mdb.Insert(fmt.Sprintf("shmem old entry %d about routing", i), types.SourceTool, old, nil)
		if err != nil {
			t.Fatalf("insert old: %v", err)
		}
	}
	// One recent fact also containing "shmem".
	recentID, err := mdb.Insert("shmem recent entry about routing", types.SourceTool, recent, nil)
	if err != nil {
		t.Fatalf("insert recent: %v", err)
	}

	// --since 1h: should return the recent fact, not "no matches".
	result, err := mdb.Recall("shmem", 20, 0, db.RecallOptions{
		Since: time.Now().Add(-1 * time.Hour),
	})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(result.Facts) == 0 {
		t.Fatal("expected --since to surface the recent fact for a low-IDF term, got 0 results")
	}
	found := false
	for _, f := range result.Facts {
		if f.ID == recentID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected recent fact %s in results, got %d facts none matching", recentID, len(result.Facts))
	}
}

func TestInsertFact_RejectsOversizedFact(t *testing.T) {
	mdb := newTestDB(t)

	big := strings.Repeat("x", types.MaxFactSize+1)
	if _, err := mdb.Insert(big, types.SourceTool, time.Now(), nil); !errors.Is(err, types.ErrFactTooLarge) {
		t.Fatalf("Insert oversized: err = %v, want types.ErrFactTooLarge", err)
	}

	// Batches skip oversized items and insert the rest — one bad record
	// must not discard a whole bulk import.
	ids, err := mdb.InsertBatch([]types.Fact{
		{Content: "small fact", Source: types.SourceUser},
		{Content: big, Source: types.SourceTool},
	})
	if err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}
	if len(ids) != 1 {
		t.Errorf("InsertBatch returned %d ids, want 1 (oversized item skipped)", len(ids))
	}
	n, err := mdb.Store.Len()
	if err != nil {
		t.Fatalf("Store.Len: %v", err)
	}
	if n != 1 {
		t.Errorf("store holds %d facts, want 1 (only the small fact)", n)
	}
}

// Share-events record sharing activity (ids and counts, no content);
// recall skips them and fills the result with memories instead.
func TestRecallSkipsShareEvents(t *testing.T) {
	mdb := newTestDB(t)
	for i := 0; i < 3; i++ {
		if _, err := mdb.Insert("[share-event] delete 1 fact(s) by alice", types.SourceTool, time.Now(),
			map[string]string{"kind": "share-event", "event": "delete", "fact_ids": "x"}); err != nil {
			t.Fatal(err)
		}
	}
	memory, err := mdb.Insert("alice decided to delete the stale fact", types.SourceUser, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, budget := range []int{0, 10000} {
		res, err := mdb.Recall("delete fact alice", 2, budget)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Facts) != 1 || res.Facts[0].ID != memory {
			t.Errorf("budget %d: recall = %+v, want only the memory", budget, res.Facts)
		}
	}
}
