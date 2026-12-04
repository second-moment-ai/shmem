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

// The prompt asks for at most maxNominations moments; an answer with
// more is held to that, so one window can't stage or auto-share an
// unbounded number of them.
func TestEvaluateCapsNominations(t *testing.T) {
	facts := scanFactsIn(t, "proj", 20)
	var parts []string
	for i := range 20 {
		parts = append(parts, fmt.Sprintf(`{"title":"t%d","summary":"s","rule":"gotchas","fact_indices":[%d],"form":"raw"}`, i, i))
	}
	noms, err := Evaluate(scanLLM{nomination: "[" + strings.Join(parts, ",") + "]"}, facts, evalRules(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != maxNominations {
		t.Fatalf("got %d nominations, want %d", len(noms), maxNominations)
	}
	if !strings.Contains(evaluatePromptTemplate, fmt.Sprintf("at most %d moments", maxNominations)) {
		t.Errorf("the prompt's limit and maxNominations disagree")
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
