package benchmarks

import (
	"fmt"
	"testing"
)

// synthMultiSessionItem builds an item whose store is comfortably larger than
// the 200-fact small-haystack threshold in evaluateRetrieval. Below that
// threshold the harness retrieves the whole store regardless of budget, which
// would mask exactly the bug this test exists to catch.
func synthMultiSessionItem(sessions, turnsPerSession int) longMemEvalItem {
	item := longMemEvalItem{
		QuestionID:   "synth-multi-session",
		QuestionType: "multi-session",
		Question:     "What did we decide about the deployment schedule?",
		Answer:       []byte(`"Thursday"`),
		QuestionDate: "2026/01/15 (Thu) 09:00",
	}
	for s := 0; s < sessions; s++ {
		sid := fmt.Sprintf("sess-%03d", s)
		turns := make([]lmeTurn, 0, turnsPerSession)
		for t := 0; t < turnsPerSession; t++ {
			turns = append(turns, lmeTurn{
				Role:    "user",
				Content: fmt.Sprintf("Session %d turn %d: we talked about the deployment schedule and the release.", s, t),
			})
		}
		item.HaystackSessions = append(item.HaystackSessions, turns)
		item.HaystackSessionIDs = append(item.HaystackSessionIDs, sid)
		item.HaystackDates = append(item.HaystackDates, "2026/01/10 (Sat) 10:00")
	}
	item.AnswerSessionIDs = []string{"sess-000"}
	return item
}

// TestEvaluateRetrievalHonoursTypeBudgets pins the routing fix.
//
// budgetForItem used to be called only by TestContextTokenRatio, while the
// study passed cfg.MaxFacts straight through to evaluateRetrieval at three
// separate call sites. Setting SHMEM_BENCH_TYPE_BUDGETS therefore produced a
// flat-budget run whose result file was labelled per-type -- the committed
// per-type numbers could not be reproduced from the code that claimed to
// produce them. The budget is now resolved inside evaluateRetrieval, so every
// caller gets it; this test fails if that routing is moved back out.
//
// No API key and no dataset: the store is synthesised.
func TestEvaluateRetrievalHonoursTypeBudgets(t *testing.T) {
	item := synthMultiSessionItem(30, 10) // 300 facts, over the 200 threshold

	memDB, factCount, _ := buildDBForItem(t, item, t.TempDir())
	defer memDB.Close()
	if factCount <= 200 {
		t.Fatalf("store has %d facts; the small-haystack pass-through would mask the budget", factCount)
	}

	cases := []struct {
		mode string // SHMEM_BENCH_TYPE_BUDGETS
		want int
	}{
		{"", 50},     // flat: the caller's maxFacts stands
		{"lean", 55}, // leanTypeBudgets["multi-session"]
		{"1", 110},   // typeBudgets["multi-session"]
		{"junk", 50}, // unrecognised mode must not silently select a table
	}

	for _, tc := range cases {
		name := tc.mode
		if name == "" {
			name = "flat"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("SHMEM_BENCH_TYPE_BUDGETS", tc.mode)

			result, recallResult := evaluateRetrieval(memDB, item, 50)

			if result.Budget != tc.want {
				t.Errorf("recorded budget = %d, want %d", result.Budget, tc.want)
			}
			if got := len(recallResult.Facts); got != tc.want {
				t.Errorf("retrieved %d facts, want %d -- the budget was not applied", got, tc.want)
			}
		})
	}
}

// TestBudgetIsRecordedEvenWhenFlat guards the reporting half: a flat run must
// still say so, or a result file cannot be told apart from a per-type one.
func TestBudgetIsRecordedEvenWhenFlat(t *testing.T) {
	t.Setenv("SHMEM_BENCH_TYPE_BUDGETS", "")
	if got := budgetMode(); got != "" {
		t.Errorf("budgetMode() = %q, want empty", got)
	}
	if got := budgetTable(); got != nil {
		t.Errorf("budgetTable() = %v, want nil for a flat run", got)
	}
	if got := describeBudget(50); got != "flat 50" {
		t.Errorf("describeBudget(50) = %q, want %q", got, "flat 50")
	}
}
