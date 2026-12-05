package staging

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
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
	checked    *[]string
}

func newCheckLLM(nomination string, checks, drafts []string) checkLLM {
	return checkLLM{nomination: nomination, mu: &sync.Mutex{}, checks: &checks, drafts: &drafts, prompts: &[]string{}, checked: &[]string{}}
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
	case strings.Contains(prompt, distill.TitlePromptLead):
		return "", nil // no headline: the item keeps its title
	case strings.Contains(prompt, checkPrompt):
		*c.checked = append(*c.checked, prompt)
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
		[]string{"TITLE: Leaky\n\nAgent scored 61% on the private eval.", "TITLE: Fixed it\n\nAgent fixed the bug."})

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
	// Your share log titles the share with the nomination's headline,
	// not the first line of what shipped.
	log, err := testPub(root, dbPath).ShareLog("", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 1 || log[0].Title != "Fixed it" || log[0].Heading() != "Fixed it" {
		t.Errorf("share log = %+v; want the share titled %q", log, "Fixed it")
	}
	// Deleted, the share keeps no title: it reads as retracted.
	memDel, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memDel.Store.Delete(types.FactID(log[0].FactID)); err != nil {
		t.Fatal(err)
	}
	memDel.Close()
	log, err = testPub(root, dbPath).ShareLog("", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 1 || log[0].Title != "" || log[0].Heading() != "(retracted)" {
		t.Errorf("share log after delete = %+v; want it untitled, retracted", log)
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
		[]string{"TITLE: Leaky\n\nAgent scored 61%.", "TITLE: Still leaky\n\nAgent scored about 60%."})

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
		[]string{"TITLE: Leaky\n\nAgent scored 61%.", "TITLE: No shareable content\n\nAgent found nothing to share from this session."})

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
	l := newCheckLLM(publicNom, []string{"not json"}, []string{"TITLE: Fix\n\nAgent fixed it."})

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

func TestShareCheckSeesSpelledOutScope(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	l := newCheckLLM(publicNom, []string{cleanCheck}, []string{"TITLE: Fix\n\nAgent fixed the bug."})

	res, _ := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if len(res.AutoShared) != 1 {
		t.Fatalf("want shared: %+v", res)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(*l.checked) != 1 || !strings.Contains((*l.checked)[0], "That covers: unpublished results and hosted ops") {
		t.Errorf("the check must judge against the same spelled-out scope as the drafter: %q", *l.checked)
	}
}

// Refusal wording in a real note, or in a raw span nobody drafted, is
// not an empty draft.
func TestShareCheckIgnoresRefusalWordsInRealText(t *testing.T) {
	long := "TITLE: Fix\n\nAgent found the error message withheld the path, so users could not tell which file failed. " +
		strings.Repeat("Now it names the file and the setting to change. ", 20)
	for name, tc := range map[string]struct{ nom, draft string }{
		"distilled": {publicNom, long},
		"raw span":  {`[{"title": "Fix", "summary": "a fix", "rule": "public", "fact_indices": [0, 1], "distill": false}]`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			root, dbPath := scanEnv(t)
			memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
			for _, c := range []string{"the old message withheld the path", "not shareable as-is, said the linter"} {
				_, _ = memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: c, Source: types.SourceUser,
					Timestamp: time.Now().Add(-time.Hour), Project: "proj"})
			}
			memDB.Save()
			memDB.Close()
			writeRules(t, root, checkRules)
			l := newCheckLLM(tc.nom, []string{cleanCheck}, []string{tc.draft})

			res, _ := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
			if len(res.AutoShared) != 1 || len(res.Blocked) != 0 {
				t.Fatalf("a clean note must ship: %+v", res)
			}
			if ps := distillPrompts(l); len(ps) > 1 || (tc.draft == "" && len(ps) != 0) {
				t.Errorf("no redraft expected, got %d distillations", len(ps))
			}
		})
	}
}

// The narrated redraft leaves out what the nomination's hide list
// names, as well as the never rules and the objection.
func TestShareCheckRedraftKeepsTheHideList(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	nom := `[{"title": "Fix", "summary": "a fix", "rule": "public", "fact_indices": [0, 1], "form": "narrate", "redact": ["the reporter's name"]}]`
	l := newCheckLLM(nom, []string{leakCheck, cleanCheck},
		[]string{"TITLE: Leaky\n\nAgent scored 61% on the private eval.", "TITLE: Fixed it\n\nAgent fixed the bug."})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ps := distillPrompts(l)
	if len(ps) != 2 || !strings.Contains(ps[1], "the reporter's name") || !strings.Contains(ps[1], "names an unpublished result") {
		t.Errorf("redraft prompt lacks the hide list or the objection: %q", ps)
	}
}

// A check that points at the lines breaking a never-rule gets those
// lines left out, and the rest shares, without narrating it all again.
func TestShareCheckDropsTheFlaggedLine(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	flagged := `{"rule": "team", "leaks": ["team-only"], "records": [1], "confidence": 0.3, "reason": "names an unpublished result"}`
	l := newCheckLLM(publicNom, []string{flagged, cleanCheck},
		[]string{"TITLE: Fix\n\n[0] Agent fixed the bug.\n[1] Agent scored 61% on the private eval."})

	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("want the rest shared: %+v", res)
	}
	if ps := distillPrompts(l); len(ps) != 1 {
		t.Errorf("narrated again instead of leaving the line out: %d drafts", len(ps))
	}
	if checks := *l.checked; len(checks) != 2 || !strings.Contains(checks[0], "[1] Agent scored 61%") || strings.Contains(checks[1], "61%") {
		t.Errorf("the second check must read the draft without the flagged line: %q", checks)
	}
	// The first line leads with the headline once minted, but each check
	// reads it once, as the draft's title, never as record 0.
	for i, c := range *l.checked {
		if strings.Count(c, "# Fix") != 1 || !strings.Contains(c, "[0] Agent fixed the bug.") {
			t.Errorf("check %d reads the headline other than once, as the title: %q", i, c)
		}
	}
	ib, _ := Open(root)
	it, _ := ib.Get(res.AutoShared[0].ID)
	ib.Close()
	if len(it.ShipIDs) != 1 {
		t.Errorf("want one line shipped, got %v", it.ShipIDs)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	if f, _ := memDB.Get(types.FactID(it.ShipIDs[0])); f == nil || f.Content != "# Fix\nAgent fixed the bug." {
		t.Errorf("shipped line = %+v, want it to lead with the headline", f)
	}
	all, _ := memDB.Store.AllByProject("proj")
	for _, f := range all {
		if strings.Contains(f.Content, "61%") {
			t.Errorf("flagged line still stored: %s", f.ID)
		}
	}
}

// A check pointing at the first line, which carries the headline,
// narrates again, and the redraft's first line leads with the new
// headline, the one the item (and so the sharer's own log) takes.
func TestShareCheckOnTheHeadlineRedrafts(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, checkRules)
	flagged := `{"rule": "team", "leaks": ["team-only"], "records": [0], "confidence": 0.3, "reason": "the headline names an unpublished result"}`
	l := newCheckLLM(publicNom, []string{flagged, cleanCheck}, []string{
		"TITLE: Fix scored 61%\n\n[0] Agent fixed the bug.\n[1] Agent ran the tests.",
		"TITLE: Fix\n\n[0] Agent fixed the bug.\n[1] Agent ran the tests.",
	})
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 {
		t.Fatalf("want the redraft shared: %+v", res)
	}
	if ps := distillPrompts(l); len(ps) != 2 {
		t.Errorf("want one redraft, got %d drafts", len(ps))
	}
	ib, _ := Open(root)
	it, _ := ib.Get(res.AutoShared[0].ID)
	ib.Close()
	if it.Title != "Fix" || len(it.ShipIDs) == 0 {
		t.Fatalf("item = %+v, want the redraft's title", it)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	if f, _ := memDB.Get(types.FactID(it.ShipIDs[0])); f == nil || f.Content != "# Fix\nAgent fixed the bug." {
		t.Errorf("redraft's first line = %+v, want it led by the new headline", f)
	}
	all, _ := memDB.Store.AllByProject("proj")
	for _, f := range all {
		if strings.Contains(f.Content, "61%") {
			t.Errorf("the flagged headline is still stored: %s %q", f.ID, f.Content)
		}
	}
}

// A check pointing at the first line, which carries the title, or at
// every line, narrates again as before.
func TestKeepUnflagged(t *testing.T) {
	for _, tc := range []struct {
		n         int
		flagged   []int
		keepFirst bool
		want      []int
	}{
		{3, []int{1}, true, []int{0, 2}},
		{3, []int{0}, true, nil},
		{3, []int{0}, false, []int{1, 2}},
		{2, []int{0, 1}, false, nil},
		{2, []int{5}, false, nil},
		{2, nil, false, nil},
	} {
		got, ok := keepUnflagged(tc.n, tc.flagged, tc.keepFirst)
		if ok != (tc.want != nil) || !slices.Equal(got, tc.want) {
			t.Errorf("keepUnflagged(%d, %v, %v) = %v, %v; want %v", tc.n, tc.flagged, tc.keepFirst, got, ok, tc.want)
		}
	}
}
