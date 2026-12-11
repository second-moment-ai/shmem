package staging

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A fact with no project is covered only by global rules. A span that
// mixes one with a project's facts must not ride that project's
// mode: share rule out; it is cross-project and stays a draft.
func TestScanMixedNoProjectSpanIsNotAutoShared(t *testing.T) {
	root, dbPath := scanEnv(t)
	private := seedScanFacts(t, dbPath, "", 1)
	seedScanFacts(t, dbPath, "loose", 1)
	writeRules(t, root, "projects:\n  - project: loose\n    mode: share\n    target: loose-team\n    rules:\n      - title: gotchas\n        criteria: c\n")

	nom := `[{"title":"mixed","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range res.AutoShared {
		for _, id := range a.FactIDs {
			if id == string(private[0]) {
				t.Fatalf("no-project fact %s auto-shared to %s under project loose's rule", id, a.Target)
			}
		}
	}
	if len(res.Nominations) != 1 {
		t.Fatalf("want the mixed span staged as one draft, got nominations=%+v auto=%+v", res.Nominations, res.AutoShared)
	}
}

// A span of one project's facts still takes that project's rule.
func TestEvaluateSingleProjectSpanKeepsProject(t *testing.T) {
	facts := scanFactsIn(t, "loose", 2)
	noms, err := Evaluate(scanLLM{nomination: `[{"title":"t","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`}, facts, evalRules(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 1 || noms[0].Project != "loose" || noms[0].CrossProject {
		t.Fatalf("got %+v, want one nomination in project loose", noms)
	}
}

// A moment made only of facts in no project is routed by global rules
// alone: a project's mode: share rule, which an unscoped scan shows the
// evaluator, must not carry it to that project's target.
func TestScanNoProjectSpanNotRoutedByProjectRule(t *testing.T) {
	root, dbPath := scanEnv(t)
	private := seedScanFacts(t, dbPath, "", 2)
	writeRules(t, root, "projects:\n  - project: loose\n    rules:\n      - title: gotchas\n        criteria: c\n        mode: share\n        target: loose-team\n")

	nom := `[{"title":"default only","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 {
		t.Fatalf("no-project facts %v auto-shared under project loose's rule: %+v", private, res.AutoShared)
	}
}

// The prompt asks for at most maxMoments moments. The cap counts
// moments (spans), not nominations: a moment aimed at two targets is two
// nominations, and both stay.
func TestCapMomentsKeepsSiblings(t *testing.T) {
	nom := func(rule string, ids ...string) Nomination { return Nomination{Rule: rule, SourceIDs: ids} }
	in := []Nomination{
		nom("a", "1"), nom("b", "1"), // moment 1, two targets
		nom("a", "2", "3"), nom("b", "3", "2"), // moment 2, same span in another order
		nom("a", "4"),
		nom("a", "5"), // a fourth moment: dropped
		nom("b", "4"), // moment 3's sibling, after it: kept
	}
	got := capMoments(in, 3)
	var rules []string
	for _, n := range got {
		rules = append(rules, n.Rule+":"+strings.Join(n.SourceIDs, ","))
	}
	want := "a:1 b:1 a:2,3 b:3,2 a:4 b:4"
	if strings.Join(rules, " ") != want {
		t.Fatalf("capMoments = %v, want %s", rules, want)
	}
}

// A scan holds the evaluator's answer to maxMoments, and nominations
// under invented rule names, which are dropped, don't use up the limit.
func TestScanCapsMomentsAfterDroppingInventedRules(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 20)
	writeRules(t, root, "projects:\n  - project: proj\n    rules:\n      - title: gotchas\n        criteria: c\n")
	var parts []string
	for i := range 3 {
		parts = append(parts, fmt.Sprintf(`{"title":"bogus %d","summary":"s","rule":"no such rule","fact_indices":[%d],"form":"raw"}`, i, i))
	}
	for i := 3; i < 20; i++ {
		parts = append(parts, fmt.Sprintf(`{"title":"real %d","summary":"s","rule":"gotchas","fact_indices":[%d],"form":"raw"}`, i, i))
	}
	res, err := Scan(root, dbPath, scanLLM{nomination: "[" + strings.Join(parts, ",") + "]"}, time.Now().Add(-2*time.Hour), "", "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != maxMoments {
		t.Fatalf("staged %d nominations, want %d: %+v", len(res.Nominations), maxMoments, res.Nominations)
	}
	for _, n := range res.Nominations {
		if strings.HasPrefix(n.Title, "bogus") {
			t.Errorf("invented-rule nomination staged: %+v", n)
		}
	}
	if !strings.Contains(evaluatePromptTemplate, fmt.Sprintf("at most %d moments", maxMoments)) {
		t.Errorf("the prompt's limit and maxMoments disagree")
	}
}

func scanFactsIn(t *testing.T, project string, n int) []types.Fact {
	t.Helper()
	var facts []types.Fact
	for i := range n {
		facts = append(facts, types.Fact{
			ID: types.NewFactID(), Content: fmt.Sprintf("fact %d", i),
			Source: types.SourceUser, Timestamp: time.Now().Add(-time.Hour), Project: project,
		})
	}
	return facts
}

func evalRules() []Rule { return []Rule{{Title: "gotchas", Criteria: "c"}} }

// A moment made only of facts in no project is from the default
// project, as every listing names those facts, so a `project: default`
// block routes it.
func TestEvaluateNoProjectSpanIsDefault(t *testing.T) {
	facts := scanFactsIn(t, "", 2)
	noms, err := Evaluate(scanLLM{nomination: `[{"title":"t","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`}, facts, evalRules(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 1 || noms[0].Project != "default" || noms[0].CrossProject {
		t.Fatalf("got %+v, want one nomination in project default", noms)
	}
}

// A rule in the `project: default` block routes facts in no project:
// its mode: share and target apply to them.
func TestScanNoProjectSpanRoutedByDefaultBlockRule(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "", 2)
	writeRules(t, root, "projects:\n  - project: default\n    rules:\n      - title: gotchas\n        criteria: c\n        mode: share\n        target: team-notes\n")

	nom := `[{"title":"untagged","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := autoSharedTargets(res); got["team-notes"] != 1 || len(got) != 1 {
		t.Fatalf("auto-shared %v (nominations %+v), want one share to team-notes", got, res.Nominations)
	}
	if n := spaceMembers(t, dbPath, "team-notes", ids); n != len(ids) {
		t.Errorf("team-notes holds %d of the %d no-project facts", n, len(ids))
	}
}

// The default block's own mode: share and target apply to a global rule
// with no mode of its own, as any project's settings do for its facts.
func TestScanNoProjectSpanTakesDefaultBlockMode(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "", 2)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: c\nprojects:\n  - project: default\n    mode: share\n    target: team-notes\n")

	nom := `[{"title":"untagged","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := autoSharedTargets(res); got["team-notes"] != 1 || len(got) != 1 {
		t.Fatalf("auto-shared %v (nominations %+v), want one share to team-notes", got, res.Nominations)
	}
}

// A span mixing facts in no project with another project's is still
// cross-project: the default block's share rule doesn't carry it out
// either.
func TestScanMixedSpanNotRoutedByDefaultBlock(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "", 1)
	seedScanFacts(t, dbPath, "loose", 1)
	writeRules(t, root, "projects:\n  - project: default\n    rules:\n      - title: gotchas\n        criteria: c\n        mode: share\n        target: team-notes\n")

	nom := `[{"title":"mixed","summary":"s","rule":"gotchas","fact_indices":[0,1],"form":"raw"}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "alice", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 || len(res.Nominations) != 1 {
		t.Fatalf("want the mixed span staged as one draft, got nominations=%+v auto=%+v", res.Nominations, res.AutoShared)
	}
}
