package staging

import (
	"strings"
	"testing"
	"time"
)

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
		"Gotchas":                                                   "gotchas",
		`"WINS"`:                                                    "wins",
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

// A nomination whose rule is no rule's title (here, another
// nomination's headline) isn't staged under the invented name: it is
// dropped with a warning, and the rest of the answer stands. A title
// in another case is the rule.
func TestScanDropsNominationUnderAnInventedRule(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 4)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n    target: team-notes\n")
	nom := `[{"title": "Importer fixed", "summary": "s", "rule": "Wins", "fact_indices": [0, 1], "form": "raw"},
	         {"title": "Timeout raised", "summary": "s", "rule": "Importer fixed", "fact_indices": [2, 3], "form": "raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Rule != "wins" || res.Nominations[0].Target != "team-notes" {
		t.Fatalf("want the one nomination under a real rule, aimed by it: %+v", res.Nominations)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `"Timeout raised"`) || !strings.Contains(res.Warnings[0], `rule "Importer fixed"`) {
		t.Errorf("warnings = %q, want the dropped nomination and the name it carried", res.Warnings)
	}
	ib, _ := Open(root)
	defer ib.Close()
	if pending, _ := ib.List(StatusStaged); len(pending) != 1 || pending[0].Rule != "wins" {
		t.Errorf("staged = %+v, want nothing under the invented rule", pending)
	}
}
