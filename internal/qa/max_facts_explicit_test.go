package qa

import "testing"

// An explicit --max-facts must survive routing. The shape budget is a good
// default, not a correction to apply to a number the user chose: asking for
// 150 facts against a 79,523-fact corpus and silently getting 120, with no
// indication why, is the defect.

func TestShapeBudget_ExplicitWins(t *testing.T) {
	cases := []struct {
		name     string
		qt       QuestionType
		caller   int
		explicit bool
		want     int
	}{
		// Both directions. Upward-only clamping would leave an explicit
		// 5 quietly serving 120 — the same silent override, halved.
		{"explicit above the shape budget", QuestionDefault, 150, true, 150},
		{"explicit below the shape budget", QuestionDefault, 5, true, 5},
		{"explicit below a point-lookup budget", QuestionKnowledgeUpdate, 3, true, 3},

		// Untouched flag keeps the tuned, shape-derived budget.
		{"default synthesis", QuestionDefault, 150, false, maxFactsSynthesis},
		{"default temporal", QuestionTemporal, 150, false, maxFactsTemporal},
		{"default knowledge-update", QuestionKnowledgeUpdate, 150, false, maxFactsPoint},

		// A nonsense explicit value falls back rather than retrieving zero
		// facts and producing a confidently empty answer.
		{"explicit zero falls back", QuestionDefault, 0, true, maxFactsSynthesis},
		{"explicit negative falls back", QuestionDefault, -1, true, maxFactsSynthesis},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := shapeBudget(c.qt, c.caller, c.explicit); got != c.want {
				t.Errorf("shapeBudget(%v, %d, %v) = %d, want %d", c.qt, c.caller, c.explicit, got, c.want)
			}
		})
	}
}

// End-to-end through routeMaxFacts, including the operator override's
// precedence over an explicit caller value.
func TestRouteMaxFacts_HonorsExplicit(t *testing.T) {
	p := &Pipeline{}

	if got := p.routeMaxFacts(QuestionDefault, 150, true, nil); got != 150 {
		t.Errorf("explicit 150 became %d", got)
	}
	if got := p.routeMaxFacts(QuestionDefault, 150, false, nil); got != maxFactsSynthesis {
		t.Errorf("default should use the shape budget, got %d", got)
	}

	// SHMEM_QA_MAX_FACTS is an operator knob and still outranks the user's
	// flag — an operator pinning a cap wants it to hold.
	t.Setenv(envMaxFactsOverride, "9")
	if got := p.routeMaxFacts(QuestionDefault, 150, true, nil); got != 9 {
		t.Errorf("operator override should outrank an explicit flag, got %d", got)
	}
}
