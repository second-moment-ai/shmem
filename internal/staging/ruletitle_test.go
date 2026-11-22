package staging

import "testing"

// The evaluator's rule name is read as the rule's title even when the
// model copies the whole rule line or the list's quotes.
func TestRuleTitle(t *testing.T) {
	rules := []Rule{{Title: "gotchas"}, {Title: "gotchas-ops"}, {Title: "wins"}}
	for got, want := range map[string]string{
		"gotchas":   "gotchas",
		`"gotchas"`: "gotchas",
		"gotchas: bugs, flaky tests and their fixes (target: team)": "gotchas",
		`"gotchas": bugs and fixes`:                                 "gotchas",
		"gotchas-ops: on-call lessons":                              "gotchas-ops",
		"gotchas (target: team)":                                    "gotchas",
		" wins ":                                                    "wins",
		"gotchasx":                                                  "gotchasx",
		"something else":                                            "something else",
	} {
		if r := ruleTitle(got, rules); r != want {
			t.Errorf("ruleTitle(%q) = %q, want %q", got, r, want)
		}
	}
}

// Evaluate returns the rule's title when the model answers with the
// rule's whole line, so the nomination keeps the rule's mode and target.
func TestEvaluateNormalizesRuleName(t *testing.T) {
	l := newCheckLLM(`[{"title": "t", "summary": "s", "rule": "gotchas: bugs and their fixes (target: team)", "fact_indices": [0]}]`, nil, nil)
	noms, err := Evaluate(l, testFacts(1), []Rule{{Title: "gotchas", Criteria: "bugs and their fixes", Target: "team"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 1 || noms[0].Rule != "gotchas" {
		t.Errorf("nominations = %+v, want rule gotchas", noms)
	}
}
