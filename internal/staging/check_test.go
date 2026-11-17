package staging

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// checkLLM answers the evaluator with a scripted nomination, each share
// check with the next scripted verdict, and each distillation with the
// next scripted draft. It records the distillation prompts.
type checkLLM struct {
	scriptedLLM
	nomination string
	mu         *sync.Mutex
	checks     *[]string
	drafts     *[]string
	prompts    *[]string
}

func newCheckLLM(nomination string, checks, drafts []string) checkLLM {
	return checkLLM{nomination: nomination, mu: &sync.Mutex{}, checks: &checks, drafts: &drafts, prompts: &[]string{}}
}

func (c checkLLM) Generate(prompt string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pop := func(q *[]string) string {
		if len(*q) == 0 {
			return ""
		}
		v := (*q)[0]
		*q = (*q)[1:]
		return v
	}
	switch {
	case strings.Contains(prompt, "ACTIVITY LOG"):
		return c.nomination, nil
	case strings.Contains(prompt, checkPrompt):
		return pop(c.checks), nil
	default:
		*c.prompts = append(*c.prompts, prompt)
		return pop(c.drafts), nil
	}
}

const (
	leakCheck  = `{"rule": "team", "leaks": ["team-only"], "confidence": 0.3, "reason": "names an unpublished result"}`
	checkRules = `never: []
x-rules:
  team: &team
    title: team
    criteria: unpublished results and hosted ops
    mode: share
    target: team-notes
  public: &public
    title: public
    criteria: open-source bugs and fixes
    mode: share
    target: public-notes
projects:
  - project: proj
    rules: [*team, *public]
  - project: public-notes
    never:
      - title: team-only
        criteria: Anything the team bucket covers.
`
	publicNom = `[{"title": "Fix", "summary": "a fix", "rule": "public", "fact_indices": [0, 1], "distill": true}]`
)

func distillPrompts(c checkLLM) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, *c.prompts...)
}

func TestShareCheckRedraftsThenShares(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	l := newCheckLLM(publicNom, []string{leakCheck, cleanCheck},
		[]string{"TITLE: Leaky\n\n## Outcome\nScored 61% on the private eval.", "TITLE: Fixed it\n\n## Outcome\nFixed the bug."})

	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("want the redraft shared: %+v", res)
	}
	if res.AutoShared[0].Title != "Fixed it" {
		t.Errorf("shared the wrong draft: %+v", res.AutoShared[0])
	}
	// The redraft was told what the check objected to, and what the
	// team bucket covers.
	ps := distillPrompts(l)
	if len(ps) != 2 || !strings.Contains(ps[1], "names an unpublished result") ||
		!strings.Contains(ps[1], "unpublished results and hosted ops") {
		t.Errorf("redraft prompt lacks the objection or the spelled-out scope: %q", ps)
	}
	// The rejected first draft is gone.
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	all, _ := memDB.Store.AllByProject("proj")
	for _, f := range all {
		if strings.Contains(f.Content, "61%") {
			t.Errorf("rejected draft still stored: %s", f.ID)
		}
	}
}

func TestShareCheckHoldsWhenStillFlagged(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	l := newCheckLLM(publicNom, []string{leakCheck, leakCheck},
		[]string{"TITLE: Leaky\n\n## Outcome\nScored 61%.", "TITLE: Still leaky\n\n## Outcome\nScored about 60%."})

	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 || len(res.Blocked) != 1 || len(res.Nominations) != 1 {
		t.Fatalf("want it held for review: %+v", res)
	}
	ib, _ := Open(root)
	it, _ := ib.Get(res.Blocked[0])
	ib.Close()
	if it.Status != StatusStaged || it.Target != "public-notes" {
		t.Errorf("held item must stay a draft aimed where it was: %+v", it)
	}
	for _, want := range []string{"held", "team-only", "suggested target: team-notes"} {
		if !strings.Contains(it.Note, want) {
			t.Errorf("note %q lacks %q", it.Note, want)
		}
	}
}

func TestShareCheckHoldsEmptyRedraft(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	l := newCheckLLM(publicNom, []string{leakCheck, cleanCheck},
		[]string{"TITLE: Leaky\n\n## Outcome\nScored 61%.", "TITLE: No shareable content\n\n## Outcome\nNothing to share from this session."})

	res, _ := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if len(res.AutoShared) != 0 || len(res.Blocked) != 1 {
		t.Fatalf("an empty redraft must not ship: %+v", res)
	}
	ib, _ := Open(root)
	it, _ := ib.Get(res.Blocked[0])
	ib.Close()
	if !strings.Contains(it.Note, "left nothing to share") {
		t.Errorf("note: %q", it.Note)
	}
}

func TestShareCheckFailsClosed(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	l := newCheckLLM(publicNom, []string{"not json"}, []string{"TITLE: Fix\n\n## Outcome\nFixed."})

	res, _ := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if len(res.AutoShared) != 0 || len(res.Blocked) != 1 {
		t.Fatalf("an unreadable check must hold, not share: %+v", res)
	}
}

func TestNeverOmissionsSpellOutBucketScope(t *testing.T) {
	root, _ := scanEnv(t)
	writeRules(t, root, checkRules)
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(neverOmissions(cfg, "public-notes"), "\n")
	if !strings.Contains(got, "Anything the team bucket covers. That covers: unpublished results and hosted ops") {
		t.Errorf("team-only not spelled out: %q", got)
	}
}
