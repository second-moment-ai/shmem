package qa

import (
	"strings"
	"testing"
)

// The anti-refusal clause and the unsupported-premise exception pull in
// opposite directions, and the prompt needs both: without the first, a
// reasoning-tuned model hedges on questions it can actually answer; without
// the second, it manufactures a specific value for questions nobody gave it
// the answer to. These tests pin both halves, because each is a one-line edit
// away from silently undoing the other.

func TestPromptKeepsBestInferenceInstruction(t *testing.T) {
	for _, qt := range []QuestionType{QuestionDefault, QuestionTemporal, QuestionKnowledgeUpdate, QuestionPreference, QuestionAggregative} {
		prompt := BuildPrompt("how many widgets did I order?", "[user] I ordered widgets.", qt, "2026-10-15", true)
		if !strings.Contains(prompt, "commit to your best inference") {
			t.Errorf("%s prompt dropped the best-inference instruction; reasoning models hedge without it", qt)
		}
	}
}

func TestPromptForbidsManufacturingUnstatedValues(t *testing.T) {
	prompt := BuildPrompt("how many widgets do I own in total?", "[user] I bought 3 widgets.", QuestionDefault, "2026-10-15", true)

	// The exception has to be scoped to the FACT asked for. Scoped to the
	// topic, it never fires on exactly the questions it exists for: the topic
	// is present, only the total is missing.
	for _, want := range []string{"premise", "never stated", "adding up"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q — without it, an unanswerable question gets a confident invented total", want)
		}
	}
}

// Budgets are shape-derived, and the ordering is the invariant that matters:
// a point lookup must stay tighter than a synthesis question, because extra
// facts are noise for one and signal for the other.
func TestBudgetOrderingByAnswerShape(t *testing.T) {
	point := budgetForQuestionType(QuestionKnowledgeUpdate)
	temporal := budgetForQuestionType(QuestionTemporal)
	synthesis := budgetForQuestionType(QuestionDefault)

	if !(point < temporal && temporal < synthesis) {
		t.Fatalf("budget ordering broken: point=%d temporal=%d synthesis=%d (want point < temporal < synthesis)",
			point, temporal, synthesis)
	}
}

// Calibration floors: the measured budget at which 95% of that type's
// LongMemEval questions have all their gold evidence in context. Below these,
// the evidence is missing before the reader is even asked, so no prompt or
// model change can recover it.
func TestBudgetsMeetMeasuredEvidenceCoverage(t *testing.T) {
	cases := []struct {
		name     string
		got      int
		measured int
	}{
		{"knowledge-update", budgetForQuestionType(QuestionKnowledgeUpdate), 19},
		{"temporal-reasoning", budgetForQuestionType(QuestionTemporal), 81},
		{"multi-session (synthesis)", budgetForQuestionType(QuestionDefault), 107},
	}
	for _, c := range cases {
		if c.got < c.measured {
			t.Errorf("%s budget %d is below the measured 95%%-coverage requirement of %d",
				c.name, c.got, c.measured)
		}
	}
}

// An explicitly-supplied budget still wins in both directions. The shape
// budget is a default, not an override — a caller asking for 5 gets 5.
func TestExplicitBudgetStillOverridesShape(t *testing.T) {
	if got := shapeBudget(QuestionDefault, 5, true); got != 5 {
		t.Errorf("explicit budget ignored: got %d, want 5", got)
	}
	if got := shapeBudget(QuestionDefault, 5, false); got != maxFactsSynthesis {
		t.Errorf("non-explicit budget should follow shape: got %d, want %d", got, maxFactsSynthesis)
	}
}
