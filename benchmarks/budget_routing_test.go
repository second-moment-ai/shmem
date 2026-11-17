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

// TestStratifiedSampleReturnsExactlyN pins the allocation fix.
//
// Each type used to be rounded independently with math.Round plus a floor of
// 1, so the parts did not sum to the whole: asking for 20 could return 21 or
// 22. That is not cosmetic -- "the run is limited to N" is load-bearing when
// deciding whether a run is small enough to write verbatim traces for, and a
// sample that can exceed its own bound cannot carry that argument.
func TestStratifiedSampleReturnsExactlyN(t *testing.T) {
	// Roughly the real LongMemEval shape: six types, very uneven.
	sizes := map[string]int{
		"single-session-user":       70,
		"single-session-assistant":  56,
		"single-session-preference": 30,
		"knowledge-update":          78,
		"temporal-reasoning":        130,
		"multi-session":             136,
	}
	var items []longMemEvalItem
	for qt, nq := range sizes {
		for i := 0; i < nq; i++ {
			items = append(items, longMemEvalItem{
				QuestionID:   fmt.Sprintf("%s-%03d", qt, i),
				QuestionType: qt,
			})
		}
	}

	for _, n := range []int{1, 3, 6, 7, 10, 13, 20, 25, 50, 101, 150, 499} {
		got := stratifiedSample(items, n)
		if len(got) != n {
			t.Errorf("stratifiedSample(n=%d) returned %d items", n, len(got))
		}
		seen := make(map[string]bool)
		for _, it := range got {
			seen[it.QuestionID] = true
		}
		if len(seen) != len(got) {
			t.Errorf("n=%d: sample contains duplicates (%d unique of %d)", n, len(seen), len(got))
		}
	}

	// n at or above the corpus size returns everything, unchanged.
	if got := stratifiedSample(items, len(items)+10); len(got) != len(items) {
		t.Errorf("n > len(items) returned %d, want %d", len(got), len(items))
	}
}

// Every type must still appear once there is room for one of each.
func TestStratifiedSampleCoversEveryTypeAtExactN(t *testing.T) {
	sizes := map[string]int{"a": 400, "b": 60, "c": 30, "d": 5, "e": 3, "f": 2}
	var items []longMemEvalItem
	for qt, nq := range sizes {
		for i := 0; i < nq; i++ {
			items = append(items, longMemEvalItem{
				QuestionID:   fmt.Sprintf("%s-%03d", qt, i),
				QuestionType: qt,
			})
		}
	}

	got := stratifiedSample(items, len(sizes)) // exactly one slot per type
	if len(got) != len(sizes) {
		t.Fatalf("returned %d items, want %d", len(got), len(sizes))
	}
	seen := make(map[string]bool)
	for _, it := range got {
		seen[it.QuestionType] = true
	}
	if len(seen) != len(sizes) {
		t.Errorf("covered %d types, want all %d: %v", len(seen), len(sizes), seen)
	}
}
