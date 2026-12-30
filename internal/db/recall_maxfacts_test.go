package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// max_facts must be an upper bound, not a hint that a token budget can
// override.
//
// Reported by a user on 0.2.28 with a 318,000-fact store: recall_memory with
// max_facts=5 returned 140 facts and consumed the entire token budget. The
// cause is in Recall's selection step — when tokenBudget > 0 it hands every
// candidate to tokens.PackByBudget and never applies maxFacts, so the cap is
// silently dropped. Only the no-budget branch honored it.
//
// This is reachable by default rather than in a corner: mcpserver's
// recall_memory defaults token_budget to DefaultMaxResultTokens (8000), so
// every MCP recall took the packing branch unless the caller explicitly
// passed token_budget=0. Temporal context expansion (GetContext, 5 neighbours
// per anchor) then grows the candidate pool well past maxFacts*2, which is
// how a cap of 5 becomes 140 returned facts.

// seedFacts inserts n keyword-matching facts.
func seedFacts(t *testing.T, memDB *MemoryDB, n int) {
	t.Helper()
	ts := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	for i := range n {
		if _, err := memDB.Insert(
			fmt.Sprintf("deployment note %04d about the parquet pushdown rollout", i),
			types.SourceLLM,
			ts.Add(time.Duration(i)*time.Minute),
			nil,
		); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecall_MaxFactsCapsResultsWithTokenBudget(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	seedFacts(t, memDB, 400)

	// Exactly what mcpserver.RecallMemory passes by default.
	const maxFacts = 5
	res, err := memDB.Recall("parquet pushdown deployment", maxFacts, 8000)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("max_facts=%d token_budget=8000 -> %d facts, %d tokens",
		maxFacts, len(res.Facts), res.TokensUsed)
	if len(res.Facts) > maxFacts {
		t.Errorf("max_facts=%d returned %d facts — cap ignored when a token budget is set",
			maxFacts, len(res.Facts))
	}
}

// The token budget must still bind when it is the tighter of the two, or
// large max_facts values would blow the response size back up.
func TestRecall_TokenBudgetStillBindsWhenTighter(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	seedFacts(t, memDB, 400)

	// Room for only a handful of facts, but a cap far above that.
	res, err := memDB.Recall("parquet pushdown deployment", 300, 200)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("max_facts=300 token_budget=200 -> %d facts, %d tokens", len(res.Facts), res.TokensUsed)
	if res.TokensUsed > 200 {
		t.Errorf("token budget exceeded: used %d of 200", res.TokensUsed)
	}
	if len(res.Facts) == 0 {
		t.Error("expected at least one fact to fit in the budget")
	}
}

// No budget: unchanged behaviour, the cap alone applies.
func TestRecall_MaxFactsWithoutTokenBudget(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	seedFacts(t, memDB, 400)

	res, err := memDB.Recall("parquet pushdown deployment", 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) > 5 {
		t.Errorf("max_facts=5 with no budget returned %d facts", len(res.Facts))
	}
}

// max_facts comes from the caller. A huge value without a token budget must
// not size an allocation: on a shared server that would let one caller
// exhaust memory for everyone.
func TestRecall_HugeMaxFactsWithoutBudget(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	seedFacts(t, memDB, 20)

	res, err := memDB.Recall("parquet pushdown deployment", 1<<50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) == 0 || len(res.Facts) > 20 {
		t.Errorf("got %d facts, want 1..20", len(res.Facts))
	}
}

// A budget that cuts nothing changes nothing: the facts come back best
// first, as they do without one, not in the packing's score-per-token
// order.
func TestRecall_LooseBudgetKeepsScoreOrder(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	seedFacts(t, memDB, 400)

	plain, err := memDB.Recall("parquet pushdown deployment", 30, 0)
	if err != nil {
		t.Fatal(err)
	}
	loose, err := memDB.Recall("parquet pushdown deployment", 30, 10_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Facts) == 0 || len(plain.Facts) != len(loose.Facts) {
		t.Fatalf("no budget: %d facts, loose budget: %d", len(plain.Facts), len(loose.Facts))
	}
	for i := range plain.Facts {
		if plain.Facts[i].ID != loose.Facts[i].ID {
			t.Fatalf("fact %d differs under a budget that cuts nothing", i)
		}
	}
}

// Keep runs before the count: a recall still fills up when most
// candidates are turned down.
func TestRecall_KeepRunsBeforeTheCut(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	seedFacts(t, memDB, 400)

	all, err := memDB.Recall("parquet pushdown deployment", 400, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Keep every seventh fact of the ranking, from below the top ten.
	want := map[types.FactID]bool{}
	for i := 10; i < len(all.Facts); i += 7 {
		want[all.Facts[i].ID] = true
	}
	res, err := memDB.Recall("parquet pushdown deployment", 10, 8000, RecallOptions{Keep: func(f types.Fact) bool { return want[f.ID] }})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) == 0 || len(res.Facts) > 10 {
		t.Fatalf("kept recall returned %d facts, want 1 to 10", len(res.Facts))
	}
	for _, f := range res.Facts {
		if !want[f.ID] {
			t.Errorf("fact %s was not kept", f.ID)
		}
	}
}
