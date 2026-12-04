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
// nomination's headline) isn't lost and isn't staged under the invented
// name: it is staged under no rule, unaimed, with a note and a warning
// that name what the model answered, and the rest of the answer
// stands. A title in another case is the rule.
func TestScanStagesNominationUnderAnInventedRuleUnaimed(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 4)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n    target: team-notes\n")
	nom := `[{"title": "Importer fixed", "summary": "s", "rule": "Wins", "fact_indices": [0, 1], "form": "raw"},
	         {"title": "Timeout raised", "summary": "s", "rule": "Importer fixed", "fact_indices": [2, 3], "form": "raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 2 || res.Nominations[0].Rule != "wins" || res.Nominations[0].Target != "team-notes" {
		t.Fatalf("want the nomination under a real rule, aimed by it, and the other one: %+v", res.Nominations)
	}
	if n := res.Nominations[1]; n.Rule != "" || n.Target != "" {
		t.Errorf("the invented-rule nomination = %+v, want no rule and no target", n)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `"Timeout raised"`) || !strings.Contains(res.Warnings[0], `rule "Importer fixed"`) {
		t.Errorf("warnings = %q, want the nomination and the name it carried", res.Warnings)
	}
	pending := stagedItems(t, root)
	if len(pending) != 2 {
		t.Fatalf("staged = %+v, want both moments", pending)
	}
	for _, it := range pending {
		if it.Title != "Timeout raised" {
			continue
		}
		if it.Rule != "" || it.Target != "" || !strings.Contains(it.Note, `rule "Importer fixed"`) || !strings.Contains(it.Note, "isn't one of your rules") {
			t.Errorf("staged item = %+v, want no rule, no target, and a note naming what the model answered", it)
		}
	}
}

// No rule matched it, so nothing shares it without review: not a
// project's share default, which would otherwise take a rule it
// doesn't know as its own.
func TestScanInventedRuleNeverAutoShares(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\nprojects:\n  - project: proj\n    mode: share\n    target: team-notes\n")
	nom := `[{"title": "Timeout raised", "summary": "s", "rule": "Importer fixed", "fact_indices": [0, 1], "form": "raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 || len(res.Nominations) != 1 || res.Nominations[0].Target != "" {
		t.Fatalf("want one unaimed nomination and nothing shared: %+v", res)
	}
	if pending := stagedItems(t, root); len(pending) != 1 || pending[0].Target != "" || pending[0].Rule != "" {
		t.Errorf("staged = %+v", pending)
	}
}

// A nomination the model gives no rule at all (empty, null, or no
// "rule" key) is unmatched like one under an invented name: a project's
// share default must not share it without review.
func TestScanNominationWithNoRuleNeverAutoShares(t *testing.T) {
	for _, rule := range []string{`"rule": "", `, `"rule": null, `, ``} {
		root, dbPath := scanEnv(t)
		seedScanFacts(t, dbPath, "proj", 3)
		writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\nprojects:\n  - project: proj\n    mode: share\n    target: team-notes\n")
		nom := `[{"title": "Timeout raised", "summary": "s", ` + rule + `"fact_indices": [0, 1], "form": "raw"}]`
		res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.AutoShared) != 0 || len(res.Nominations) != 1 || res.Nominations[0].Target != "" {
			t.Fatalf("%q: want one unaimed nomination and nothing shared: %+v", rule, res)
		}
		pending := stagedItems(t, root)
		if len(pending) != 1 || pending[0].Target != "" || !strings.Contains(pending[0].Note, "named no rule") {
			t.Errorf("%q: staged = %+v, want it unaimed with a note", rule, pending)
		}
	}
}

// An unmatched nomination overlapping a real rule's doesn't take that
// one's rule, target or auto-share, whichever the model lists first:
// they stay two items, the real one shared and the other unaimed.
func TestScanInventedRuleDoesNotAbsorbARealOne(t *testing.T) {
	real := `{"title": "Importer fixed", "summary": "s", "rule": "wins", "fact_indices": [0, 1, 2], "form": "raw"}`
	invented := `{"title": "Timeout raised", "summary": "s", "rule": "Importer fixed", "fact_indices": [1, 2, 3], "form": "raw"}`
	for name, nom := range map[string]string{
		"invented first": "[" + invented + ", " + real + "]",
		"real first":     "[" + real + ", " + invented + "]",
	} {
		root, dbPath := scanEnv(t)
		seedScanFacts(t, dbPath, "proj", 4)
		writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n    mode: share\n    target: team-notes\n")
		res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.AutoShared) != 1 || res.AutoShared[0].Rule != "wins" || res.AutoShared[0].Target != "team-notes" || len(res.AutoShared[0].FactIDs) != 3 {
			t.Fatalf("%s: the real rule's span must auto-share whole to its target: %+v", name, res)
		}
		pending := stagedItems(t, root)
		if len(pending) != 1 || pending[0].Rule != "" || pending[0].Target != "" || pending[0].Title != "Timeout raised" {
			t.Errorf("%s: staged = %+v, want only the unmatched moment, unaimed", name, pending)
		}
	}
}

// A later scan's aimed nomination doesn't fold into the unaimed item an
// unmatched one left, and an unmatched one doesn't fold into an aimed
// item; an unmatched one does join an unaimed item.
func TestUnmatchedNominationMergesOnlyIntoUnaimed(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 5)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n    mode: draft\n    target: team-notes\n")
	scan := func(nom string) ScanResult {
		t.Helper()
		res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	scan(`[{"title": "Timeout raised", "summary": "s", "rule": "nope", "fact_indices": [0, 1], "form": "raw"}]`)
	scan(`[{"title": "Importer fixed", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "raw"}]`)
	pending := stagedItems(t, root)
	if len(pending) != 2 {
		t.Fatalf("staged = %+v, want the unaimed item and the aimed one apart", pending)
	}
	scan(`[{"title": "More timeout", "summary": "s", "rule": "nope too", "fact_indices": [0, 1, 2, 3], "form": "raw"}]`)
	pending = stagedItems(t, root)
	if len(pending) != 2 {
		t.Fatalf("staged = %+v, want the second unmatched one merged into the first", pending)
	}
	for _, it := range pending {
		switch it.Rule {
		case "wins":
			if it.Target != "team-notes" || len(it.SourceIDs) != 2 {
				t.Errorf("the aimed item changed: %+v", it)
			}
		case "":
			if it.Target != "" || len(it.SourceIDs) != 4 {
				t.Errorf("the unaimed item = %+v, want the union of the two unmatched spans", it)
			}
		}
	}
}

// ruleless puts unmatched nominations last, so the cap on moments
// drops them before a real rule's, and they form no sibling group.
func TestRulelessOrdersAndStaysOutOfSiblingGroups(t *testing.T) {
	rules := []Rule{{Title: "wins", Target: "team-notes"}}
	cfg := RulesConfig{Rules: rules, Projects: []ProjectRule{{Project: "proj", Mode: ModeShare, Target: "other"}}}
	in := []Nomination{
		{Title: "x", Rule: "nope", Project: "proj", SourceIDs: []string{"a"}},
		{Title: "a", Rule: "wins", Project: "proj", SourceIDs: []string{"a"}},
		{Title: "b", Rule: "wins", Project: "proj", SourceIDs: []string{"b"}},
		{Title: "y", Rule: "", Project: "proj", SourceIDs: []string{"y"}},
		{Title: "c", Rule: "wins", Project: "proj", SourceIDs: []string{"c"}},
	}
	got := ruleless(in, rules)
	var order []string
	for _, n := range got {
		order = append(order, n.Title)
		if want := n.Title == "x" || n.Title == "y"; n.unmatched != want || (want && n.Rule != "") {
			t.Errorf("%s: unmatched = %v, rule = %q", n.Title, n.unmatched, n.Rule)
		}
	}
	if strings.Join(order, "") != "abcxy" || got[3].named != "nope" || got[4].named != "" {
		t.Fatalf("order = %v, named = %q %q", order, got[3].named, got[4].named)
	}
	capped := capMoments(got, 3)
	if len(capped) != 4 || capped[3].Title != "x" { // x shares a's span, so it is no fourth moment
		t.Errorf("capped = %+v, want the three real moments, and x on a's span", capped)
	}
	if g := newSiblingGroups(cfg, got); len(g.groups) != 0 {
		t.Errorf("sibling groups = %+v, want none: an unmatched nomination is aimed nowhere", g.groups)
	}
}
