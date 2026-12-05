package qa

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Retrieval routing after the memory-relevance gate was removed.
//
// What the gate did: fronted every ask with an LLM call classifying whether
// memory would help, and on a "memory-irrelevant" verdict returned the
// string "Memory-irrelevant prompt — skipped retrieval." instead of an
// answer. It was never benchmarked; PR #159's own data measured
// memory-irrelevant prompts as having the HIGHEST win rate with retrieval
// on; and it cost ~1.4s on 100% of asks to save ~7s on the ~12% it fired on
// (break-even 17.9%). Calibration against real judge outcomes found no
// retrieval-side threshold that could replace it: skipping below 10 facts
// would have destroyed 9% of the cases where memory actually won.
//
// What survives: the fact budget still varies by the question's answer
// shape, which is regex-derived and free.

// routeFixtureFacts returns 60 facts so budgets below 60 are observable.
func routeFixtureFacts() []types.Fact {
	ts := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	out := make([]types.Fact, 0, 60)
	for i := 0; i < 60; i++ {
		out = append(out, types.Fact{
			ID:        types.FactID(fmt.Sprintf("f%02d", i)),
			Content:   fmt.Sprintf("shmem note %02d about retrieval", i),
			Source:    types.SourceLLM,
			Timestamp: ts.Add(time.Duration(i) * time.Minute),
			Metadata:  map[string]string{},
		})
	}
	return out
}

const fixtureCorpusSize = 60

func wantBudget(question string) int {
	b := sizeLimitFromEnv().scaleBudget(budgetForQuestionType(ClassifyQuestion(question)))
	if b > fixtureCorpusSize {
		return fixtureCorpusSize
	}
	return b
}

// The budget still follows the question's answer shape.
func TestRouteMaxFacts_BudgetsByQuestionShape(t *testing.T) {
	p := &Pipeline{}
	cases := []struct {
		question string
		want     int
	}{
		{"what do you know about my work on retrieval?", maxFactsSynthesis},
		{"when did I first mention retrieval?", maxFactsTemporal},
		{"what is my current setup?", maxFactsPoint},
	}
	for _, c := range cases {
		t.Run(c.question, func(t *testing.T) {
			qt := ClassifyQuestion(c.question)
			if got := p.routeMaxFacts(qt, 150, false, nil); got != c.want {
				t.Errorf("routeMaxFacts(%v) = %d, want %d", qt, got, c.want)
			}
		})
	}
}

// The operator override still wins over everything.
func TestRouteMaxFacts_OverrideWins(t *testing.T) {
	t.Setenv(envMaxFactsOverride, "7")
	p := &Pipeline{}
	if got := p.routeMaxFacts(QuestionDefault, 150, false, nil); got != 7 {
		t.Errorf("SHMEM_QA_MAX_FACTS should win, got %d", got)
	}
}

// A malformed override is ignored (loudly) rather than retrieving zero.
func TestRouteMaxFacts_InvalidOverrideIgnored(t *testing.T) {
	for _, bad := range []string{"abc", "0", "-3"} {
		t.Run(bad, func(t *testing.T) {
			t.Setenv(envMaxFactsOverride, bad)
			p := &Pipeline{}
			if got := p.routeMaxFacts(QuestionDefault, 150, false, nil); got != maxFactsSynthesis {
				t.Errorf("invalid override %q should fall back to the shape budget, got %d", bad, got)
			}
		})
	}
}

// THE REGRESSION GUARD FOR THE REMOVAL. Ask must never short-circuit: no
// prompt may produce the old marker answer, and retrieval must always run.
// A generic prompt is the case the gate used to intercept.
func TestAsk_NeverSkipsRetrieval(t *testing.T) {
	for _, question := range []string{
		"write a python function that reverses a string",
		"how do I render markdown to pdf?",
		"what did we decide about retrieval?",
	} {
		t.Run(question, func(t *testing.T) {
			p, capture := newTestPipeline(t, routeFixtureFacts(), "synthesized answer.")
			res, err := p.Ask(question, 150, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Answer == "Memory-irrelevant prompt — skipped retrieval." {
				t.Fatal("the removed gate is back: ask short-circuited instead of answering")
			}
			if res.FactsConsulted == 0 {
				t.Errorf("retrieval should have run, got 0 facts")
			}
			if capture.calls() == 0 {
				t.Errorf("synthesis should have been called")
			}
			if want := wantBudget(question); res.FactsConsulted > want {
				t.Errorf("consulted %d facts, budget was %d", res.FactsConsulted, want)
			}
		})
	}
}

// The gate cost one LLM round-trip on every ask. Exactly one call should
// now reach the LLM: synthesis. If a second appears, something re-introduced
// a pre-retrieval model call.
func TestAsk_MakesExactlyOneLLMCall(t *testing.T) {
	p, capture := newTestPipeline(t, routeFixtureFacts(), "synthesized answer.")
	if _, err := p.Ask("what did we decide about retrieval?", 150, nil); err != nil {
		t.Fatal(err)
	}
	if got := capture.calls(); got != 1 {
		t.Errorf("want exactly 1 LLM call (synthesis), got %d", got)
	}
}
