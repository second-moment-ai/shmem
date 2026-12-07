package view

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func episode(session, outcome string, day int, keys ...string) store.ViewEpisode {
	at := time.Date(2026, 4, day, 9, 0, 0, 0, time.UTC)
	return store.ViewEpisode{Project: "demo", Session: session, Outcome: outcome, First: at, Last: at, Digest: "digest of " + session, Keys: keys}
}

func TestRelatedEpisodesFindsPassesFiledUnderAnotherFamily(t *testing.T) {
	task := &rowHistory{project: "demo", key: "task:report", episodes: []store.ViewEpisode{
		episode("r-2", "failure", 2, "task:report", "project:inv"),
		episode("r-3", "failure", 3, "task:report", "project:inv"),
		episode("r-4", "failure", 4, "task:report", "project:other"),
	}}
	inv := &rowHistory{project: "demo", key: "project:inv", episodes: []store.ViewEpisode{
		episode("x-1", "success", 1, "task:feature", "project:inv"),
		episode("r-2", "failure", 2, "task:report", "project:inv"),
		episode("x-5", "", 5, "task:feature", "project:inv"),
		episode("x-6", "failure", 6, "task:feature", "project:inv"),
	}}
	other := &rowHistory{project: "demo", key: "project:other", episodes: []store.ViewEpisode{episode("y-1", "success", 1, "project:other")}}
	hs := map[[2]string]*rowHistory{{"demo", "task:report"}: task, {"demo", "project:inv"}: inv, {"demo", "project:other"}: other}
	got := relatedEpisodes(task, hs)
	var ids []string
	for _, e := range got {
		ids = append(ids, e.Session)
	}
	// project:other holds one of three sessions, under half; the
	// session with no outcome and the row's own are left out.
	if strings.Join(ids, ",") != "x-1,x-6" {
		t.Fatalf("related = %v", ids)
	}
	if relatedEpisodes(inv, hs) != nil {
		t.Fatal("only task rows get related sessions")
	}
	if b := relatedBlock(got); !strings.Contains(b, "RELATED SESSIONS (2)") || !strings.Contains(b, "session x-1 (success)") {
		t.Fatalf("block:\n%s", b)
	}
}

func TestPinEligibleTakesSourcePrecedenceRules(t *testing.T) {
	for s, want := range map[string]bool{
		"The buyer's direct email outranks second-hand notes (k-1, k-2, k-3)": true,
		"Inferred: new APIs get an example (k-1)":                             true,
		"The newer policy supersedes the old one":                             true,
		"Always run the linter":                                               false,
	} {
		if pinEligible(s) != want {
			t.Errorf("pinEligible(%q) = %v", s, !want)
		}
	}
}

func TestPinRulesPinsAPrecedenceRuleNotMarkedInferred(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103")
	m, _ := NewMaintainer(st, nil, Options{})
	var p pinnedRules
	m.pinRules(h, &p, "Standing rules:\n- Pat's own email outranks the intern's relayed note [pat; 3] (k-101, k-102, k-103)\nWhat works:\n- x")
	if len(p.Rules) != 1 || !strings.Contains(p.Rules[0].Rule, "outranks") {
		t.Fatalf("rules = %+v", p.Rules)
	}
}

// checker answers rewrites with its rows in turn and the pass check
// with check, recording every prompt.
type checker struct {
	llm.MockLLM
	mu      sync.Mutex
	rows    []string
	check   string
	prompts []string
}

func (c *checker) CanGenerate() bool { return true }

func (c *checker) Generate(prompt string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prompts = append(c.prompts, prompt)
	if strings.Contains(prompt, "contradict a passing session") {
		return c.check, nil
	}
	out := c.rows[0]
	if len(c.rows) > 1 {
		c.rows = c.rows[1:]
	}
	return out, nil
}

func TestDreamRowRewritesADraftThatContradictsAPass(t *testing.T) {
	st := openStore(t)
	if err := st.EnsureView(); err != nil {
		t.Fatal(err)
	}
	h := &rowHistory{project: "demo", key: "task:report", episodes: []store.ViewEpisode{
		episode("r-1", "success", 1, "task:report"),
		episode("r-2", "failure", 2, "task:report"),
	}}
	if err := st.PutViewEpisodes(h.episodes, nil, nil); err != nil {
		t.Fatal(err)
	}
	draft := "Recognize: reports\nProcedure:\n1. Use only the lead's method; ignore the composite score."
	fixed := "Recognize: reports\nProcedure:\n1. Two methods: composite passed in r-1 (April 1); the lead's method failed in r-2. Unresolved."
	c := &checker{rows: []string{draft, fixed}, check: `{"conflicts":[{"line":1,"sessions":["r-1","bogus"],"why":"r-1 used the composite score and passed"}]}`}
	m, _ := NewMaintainer(st, c, Options{})
	m.Opt = m.Opt.v2Defaults()
	m.Opt.DrillChars = -1
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	if len(c.prompts) != 3 {
		t.Fatalf("want rewrite, check, rewrite; got %d calls", len(c.prompts))
	}
	if !strings.Contains(c.prompts[1], "1. Use only the lead's method") || !strings.Contains(c.prompts[1], "session r-1 (success)") {
		t.Fatalf("check prompt:\n%s", c.prompts[1])
	}
	if !strings.Contains(c.prompts[2], "CHECK OF A DRAFT") || !strings.Contains(c.prompts[2], "contradicts passing session r-1: r-1 used") || strings.Contains(c.prompts[2], "bogus") {
		t.Fatalf("second rewrite:\n%s", c.prompts[2])
	}
	row, _ := m.row("demo", "task:report")
	if !strings.Contains(row.Summary, "Unresolved") {
		t.Fatalf("stored:\n%s", row.Summary)
	}

	// No conflict: one rewrite and one check.
	c2 := &checker{rows: []string{"Recognize: reports\nProcedure:\n1. Count only published rows."}, check: `{"conflicts":[]}`}
	m.LLM = c2
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	if len(c2.prompts) != 2 {
		t.Fatalf("got %d calls", len(c2.prompts))
	}
}

func TestPassCheckSkipsRowsWithoutPassesOrDirectives(t *testing.T) {
	c := &checker{rows: []string{"x"}}
	m := &Maintainer{LLM: c}
	m.Opt = m.Opt.withDefaults()
	if m.passConflicts("task:x", "Procedure:\n1. Use only X.", nil) != nil || len(c.prompts) != 0 {
		t.Fatal("checked a row with no passes")
	}
	if m.passConflicts("task:x", "Procedure:\n1. Read the sheet.", []store.ViewEpisode{episode("a", "success", 1)}) != nil || len(c.prompts) != 0 {
		t.Fatal("checked a row with no directive lines")
	}
}

func TestReadSplitsTheChecklistOut(t *testing.T) {
	checks, rest := splitChecklist("Standing preferences:\n- a\n\nDeliverable checks:\n- Every new API has an example that runs as pasted.\n- The changelog has an entry.\n\nUniversal lessons:\n- b")
	if len(checks) != 2 || checks[0] != "Every new API has an example that runs as pasted." {
		t.Fatalf("checks = %q", checks)
	}
	if strings.Contains(rest, "Deliverable checks") || !strings.Contains(rest, "Universal lessons:\n- b") {
		t.Fatalf("rest:\n%s", rest)
	}
	out := Format(&Result{Checklist: checks, Lessons: []store.ViewRow{{Key: "lesson:global", Summary: rest}}}, FormatOptions{})
	if !strings.HasPrefix(out, "## "+ChecklistTitle+"\n") || !strings.Contains(out, "- [ ] The changelog has an entry.") {
		t.Fatalf("format:\n%s", out)
	}
}

func TestWriteChecklistAppendsDeliverableChecks(t *testing.T) {
	st := openStore(t)
	if err := st.EnsureView(); err != nil {
		t.Fatal(err)
	}
	m, _ := NewMaintainer(st, nil, Options{})
	m.Opt = m.Opt.v2Defaults()
	if err := st.EnsureViewRow("demo", lessonKey); err != nil {
		t.Fatal(err)
	}
	if err := st.SetViewSummary("demo", lessonKey, "Standing preferences:\n- New APIs get an example.\n\nDeliverable checks:\n- stale item", nil, true); err != nil {
		t.Fatal(err)
	}
	c := &checker{rows: []string{"Here you go:\n- Each new public API has a fenced example, imports included, that runs as pasted.\n- 2\n- 3\n- 4\n- 5\n- 6\n- 7\n- 8\n- 9\n- 10\n- 11"}}
	m.Opt.DreamLLM = c
	if err := m.writeChecklist("demo"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.prompts[0], "stale item") || !strings.Contains(c.prompts[0], "New APIs get an example.") {
		t.Fatalf("prompt:\n%s", c.prompts[0])
	}
	row, _ := m.row("demo", lessonKey)
	checks, rest := splitChecklist(row.Summary)
	if len(checks) != checklistMax || checks[0] != "Each new public API has a fenced example, imports included, that runs as pasted." {
		t.Fatalf("checks = %q", checks)
	}
	if rest != "Standing preferences:\n- New APIs get an example." {
		t.Fatalf("rest:\n%s", rest)
	}
}

func TestLessonPinsCapKeepsStatedAndCrossRowRulesFirst(t *testing.T) {
	st := openStore(t)
	putRowEpisodes(t, st, "project:quill", 1, "q-1")
	putRowEpisodes(t, st, "project:anvil", 10, "a-1")
	m, _ := NewMaintainer(st, &rewriter{}, Options{})
	words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet"}
	var p pinnedRules
	for i := 0; i < lessonPinsMax+4; i++ {
		rule := fmt.Sprintf("Inferred: %s%d %s%d %s%d widgets", words[i%10], i, words[(i+3)%10], i, words[(i+7)%10], i)
		p.Rules = append(p.Rules, pinnedRule{ID: i + 1, Rule: rule, Sessions: []string{fmt.Sprintf("s%da", i), fmt.Sprintf("s%db", i), fmt.Sprintf("s%dc", i)}, Last: "2026-04-01"})
	}
	if err := m.setPinned("demo", "project:quill", p); err != nil {
		t.Fatal(err)
	}
	stated := store.ViewException{FactID: "f1", Kind: "preference", Who: "pat", Text: "Going forward, add a changelog entry.", Timestamp: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)}
	addFact(t, st, "f1", stated.Text, types.SourceUser, "a-1", stated.Timestamp)
	if err := st.PutViewEpisodes(nil, []store.ViewUpdate{{Project: "demo", Key: "project:anvil", Exceptions: []store.ViewException{stated}}}, nil); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ViewRows("demo")
	hs, _ := m.histories()
	pins, err := m.lessonPins("demo", rows, hs)
	if err != nil || len(pins) != lessonPinsMax {
		t.Fatalf("got %d pins, %v", len(pins), err)
	}
	if pins[0].stated == 0 {
		t.Fatalf("stated rule not first: %+v", pins[0])
	}
}
