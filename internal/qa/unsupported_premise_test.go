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
	prompt := BuildPrompt("how many widgets did I order?", "[user] I ordered widgets.", "2026-10-15", true)
	if !strings.Contains(prompt, "commit to your best inference") {
		t.Error("prompt dropped the best-inference instruction; reasoning models hedge without it")
	}
}

func TestPromptForbidsManufacturingUnstatedValues(t *testing.T) {
	prompt := BuildPrompt("how many widgets do I own in total?", "[user] I bought 3 widgets.", "2026-10-15", true)

	// The exception has to be scoped to the FACT asked for. Scoped to the
	// topic, it never fires on exactly the questions it exists for: the topic
	// is present, only the total is missing.
	for _, want := range []string{"premise", "never stated", "adding up"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q — without it, an unanswerable question gets a confident invented total", want)
		}
	}
}

// Calibration floor: the largest measured budget at which 95% of a
// LongMemEval question type's questions have all their gold evidence in
// context (multi-session, 107). Below it, the evidence is missing before the
// reader is even asked, so no prompt or model change can recover it.
func TestBudgetMeetsMeasuredEvidenceCoverage(t *testing.T) {
	if maxFactsBase < 107 {
		t.Errorf("base budget %d is below the measured 95%%-coverage requirement of 107", maxFactsBase)
	}
}

// An explicitly-supplied budget still wins in both directions. The base
// budget is a default, not an override — a caller asking for 5 gets 5.
func TestExplicitBudgetStillOverridesDefault(t *testing.T) {
	if got := factBudget(5, true); got != 5 {
		t.Errorf("explicit budget ignored: got %d, want 5", got)
	}
	if got := factBudget(5, false); got != maxFactsBase {
		t.Errorf("non-explicit budget should be the default: got %d, want %d", got, maxFactsBase)
	}
}
