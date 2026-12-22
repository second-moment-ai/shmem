package qa

import "testing"

// An explicit --max-facts must survive routing. The default budget is a good
// default, not a correction to apply to a number the user chose: asking for
// 150 facts against a 79,523-fact corpus and silently getting 120, with no
// indication why, is the defect.

func TestFactBudget_ExplicitWins(t *testing.T) {
	cases := []struct {
		name     string
		caller   int
		explicit bool
		want     int
	}{
		// Both directions. Upward-only clamping would leave an explicit
		// 5 quietly serving 120 — the same silent override, halved.
		{"explicit above the default budget", 150, true, 150},
		{"explicit below the default budget", 5, true, 5},

		// Untouched flag keeps the default budget.
		{"default", 150, false, maxFactsBase},

		// A nonsense explicit value falls back rather than retrieving zero
		// facts and producing a confidently empty answer.
		{"explicit zero falls back", 0, true, maxFactsBase},
		{"explicit negative falls back", -1, true, maxFactsBase},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := factBudget(c.caller, c.explicit); got != c.want {
				t.Errorf("factBudget(%d, %v) = %d, want %d", c.caller, c.explicit, got, c.want)
			}
		})
	}
}

// End-to-end through routeMaxFacts, including the operator override's
// precedence over an explicit caller value.
func TestRouteMaxFacts_HonorsExplicit(t *testing.T) {
	p := &Pipeline{}

	if got := p.routeMaxFacts(150, true, nil); got != 150 {
		t.Errorf("explicit 150 became %d", got)
	}
	if got := p.routeMaxFacts(150, false, nil); got != maxFactsBase {
		t.Errorf("default should use the default budget, got %d", got)
	}

	// SHMEM_QA_MAX_FACTS is an operator knob and still outranks the user's
	// flag — an operator pinning a cap wants it to hold.
	t.Setenv(envMaxFactsOverride, "9")
	if got := p.routeMaxFacts(150, true, nil); got != 9 {
		t.Errorf("operator override should outrank an explicit flag, got %d", got)
	}
}
