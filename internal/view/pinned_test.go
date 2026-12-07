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

// rewriter answers rewrites with its rows in turn and lessons with
// lesson, recording every prompt.
type rewriter struct {
	llm.MockLLM
	mu      sync.Mutex
	rows    []string
	lesson  string
	pool    string
	prompts []string
}

func (s *rewriter) CanGenerate() bool { return true }

func (s *rewriter) Generate(prompt string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompts = append(s.prompts, prompt)
	if strings.Contains(prompt, "cross-cutting lessons") {
		return s.lesson, nil
	}
	if strings.Contains(prompt, "conduct hazards for a future agent") {
		return "Conduct hazards: none", nil
	}
	if strings.Contains(prompt, "state the same standing rule in different words") {
		if s.pool == "" {
			return `{"groups":[]}`, nil
		}
		return s.pool, nil
	}
	out := s.rows[0]
	if len(s.rows) > 1 {
		s.rows = s.rows[1:]
	}
	return out, nil
}

// putEpisodes stores sessions for the person:pat row, a day apart.
func putEpisodes(t *testing.T, st *store.FactStore, sessions ...string) *rowHistory {
	t.Helper()
	if err := st.EnsureView(); err != nil {
		t.Fatal(err)
	}
	h := &rowHistory{project: "demo", key: "person:pat"}
	for i, s := range sessions {
		at := time.Date(2026, 4, 1+i, 9, 0, 0, 0, time.UTC)
		h.episodes = append(h.episodes, store.ViewEpisode{Project: "demo", Session: s, First: at, Last: at, Digest: "digest of " + s, Keys: []string{"person:pat"}})
	}
	if err := st.PutViewEpisodes(h.episodes, nil, nil); err != nil {
		t.Fatal(err)
	}
	return h
}

const rowWithRules = `Recognize: work for Pat
Standing rules:
- Inferred: new CLI flags get a copyable shell example [pat; 3; 2026-04-03] (k-101, k-102, k-103)
- Inferred: keep commit subjects under 50 characters [pat; 2] (k-101, k-104)
- Inferred: docs pages get a diagram [pat; 3] (k-101, k-999, nope)
- Always run the linter before pushing [pat; stated; 3] (k-101, k-102, k-103)
What works:
- small commits`

func TestPinRulesPinsInferredRulesBackedBySessions(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	m, _ := NewMaintainer(st, nil, Options{})
	var p pinnedRules
	text := m.pinRules(h, &p, rowWithRules)
	if text != rowWithRules {
		t.Fatalf("a first rewrite changed:\n%s", text)
	}
	// Only the inferred rule three of the row's own sessions show: two
	// sessions are too few, ids outside the history don't count, and a
	// stated rule is the row's verbatim exceptions' business.
	if len(p.Rules) != 1 || !strings.Contains(p.Rules[0].Rule, "copyable shell example") {
		t.Fatalf("pinned %+v", p.Rules)
	}
	r := p.Rules[0]
	if strings.Join(r.Sessions, ",") != "k-101,k-102,k-103" || r.Last != "2026-04-03" || r.ID != 1 {
		t.Fatalf("record %+v", r)
	}
}

func TestPinRulesPutsBackARuleTheRewriteLeftOut(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	m, _ := NewMaintainer(st, nil, Options{})
	var p pinnedRules
	m.pinRules(h, &p, rowWithRules)
	if !strings.Contains(pinnedBlock(p), "(P1)") {
		t.Fatalf("block lacks the tag:\n%s", pinnedBlock(p))
	}
	later := "Recognize: work for Pat\nStanding rules:\n- Answer in chat [pat; 1]\nWhat works:\n- small commits"
	text := m.pinRules(h, &p, later)
	want := "Standing rules:\n- Answer in chat [pat; 1]\n- Inferred: new CLI flags get a copyable shell example"
	if !strings.Contains(text, want) || strings.Index(text, "copyable") > strings.Index(text, "What works:") {
		t.Fatalf("rule not put back under Standing rules:\n%s", text)
	}
	// A rewrite with no Standing rules section gets one.
	text = m.pinRules(h, &p, "Recognize: work for Pat\nFacts:\n- repo at /app")
	if !strings.Contains(text, "Standing rules:\n- Inferred: new CLI flags") || strings.Index(text, "Standing rules:") > strings.Index(text, "Facts:") {
		t.Fatalf("no section opened before Facts:\n%s", text)
	}
}

func TestPinRulesRestatedKeepsTagsOutAndGrows(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	m, _ := NewMaintainer(st, nil, Options{})
	var p pinnedRules
	m.pinRules(h, &p, rowWithRules)
	text := m.pinRules(h, &p, "Standing rules:\n- New CLI flags get a runnable example [pat; 4] (k-101, k-104) (P1)")
	if strings.Contains(text, "(P1)") || strings.Count(text, "example") != 1 {
		t.Fatalf("restated rule: %q", text)
	}
	if len(p.Rules) != 1 || len(p.Rules[0].Sessions) != 4 || p.Rules[0].Last != "2026-04-04" {
		t.Fatalf("record %+v", p.Rules)
	}
}

func TestPinRulesDropsOnlyWhenTheRowSaysSo(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	m, _ := NewMaintainer(st, nil, Options{})
	var p pinnedRules
	m.pinRules(h, &p, rowWithRules)
	drop := "Standing rules:\n- Dropped (P1): shell examples, because Pat asked for none from now on (k-104, 2026-04-04)"
	text := m.pinRules(h, &p, drop)
	if p.Rules[0].Status != "dropped" || !strings.Contains(p.Rules[0].Note, "because Pat asked") {
		t.Fatalf("record %+v", p.Rules[0])
	}
	if !strings.Contains(text, "Dropped: shell examples, because") || strings.Contains(text, "Inferred: new CLI flags") {
		t.Fatalf("text %q", text)
	}
	if pinnedBlock(p) != "" {
		t.Fatal("a dropped rule is still fed back")
	}
	// A restated rule whose own words say "reversed" still stands.
	var q pinnedRules
	m.pinRules(h, &q, rowWithRules)
	m.pinRules(h, &q, "Standing rules:\n- Inferred: new CLI flags get a copyable shell example, reversed flags too (P1)")
	if q.Rules[0].Status != "" {
		t.Fatalf("restated rule dropped: %+v", q.Rules[0])
	}
	// Restating the dropped rule untagged does not pin it again.
	m.pinRules(h, &p, rowWithRules)
	if len(p.Rules) != 1 || p.Rules[0].Status != "dropped" {
		t.Fatalf("records %+v", p.Rules)
	}
}

func TestDreamRowFeedsPinnedRulesBack(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	l := &rewriter{rows: []string{rowWithRules, "Recognize: work for Pat\nWhat works:\n- small commits"}}
	m, _ := NewMaintainer(st, l, Options{})
	m.Opt = m.Opt.v2Defaults()
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(l.prompts[0], "PERSISTED RULES") {
		t.Fatal("the first rewrite had nothing to persist")
	}
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(l.prompts[1], "PERSISTED RULES") || !strings.Contains(l.prompts[1], "copyable shell example [pat; 3; 2026-04-03] (k-101, k-102, k-103) (P1) [3 sessions: k-101, k-102, k-103; latest 2026-04-03]") {
		t.Fatalf("second rewrite not shown the record:\n%s", l.prompts[1])
	}
	row, _ := m.row("demo", "person:pat")
	if !strings.Contains(row.Summary, "Standing rules:\n- Inferred: new CLI flags get a copyable shell example") {
		t.Fatalf("stored row lost the rule:\n%s", row.Summary)
	}
}

func TestLessonsCarryPinnedAndStatedRules(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	stated := store.ViewException{FactID: "f9", Kind: "preference", Who: "pat", Text: "Going forward, add a release note for every user-facing change.", Timestamp: time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)}
	other := store.ViewException{FactID: "f8", Kind: "rule", Text: "Leave the version number alone for now.", Timestamp: time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC)}
	addFact(t, st, "f9", stated.Text, types.SourceUser, "k-102", stated.Timestamp)
	addFact(t, st, "f8", other.Text, types.SourceUser, "k-104", other.Timestamp)
	if err := st.PutViewEpisodes(nil, []store.ViewUpdate{{Project: "demo", Key: "scope:release-notes", Exceptions: []store.ViewException{stated, other}}}, nil); err != nil {
		t.Fatal(err)
	}
	// The lesson keeps the stated rule, tagged, and leaves the pinned one out.
	l := &rewriter{rows: []string{rowWithRules}, lesson: "Standing preferences:\n- pat: release notes for user-facing changes (G2)\nUniversal lessons:\n- test first"}
	m, _ := NewMaintainer(st, l, Options{})
	m.Opt = m.Opt.v2Defaults()
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SetViewSummary("demo", "scope:release-notes", "Standing rules:\n- release notes", nil, true); err != nil {
		t.Fatal(err)
	}
	if err := m.writeLessons("demo"); err != nil {
		t.Fatal(err)
	}
	var lp string
	for _, p := range l.prompts {
		if strings.Contains(p, "cross-cutting lessons") {
			lp = p
		}
	}
	if !strings.Contains(lp, "copyable shell example") || !strings.Contains(lp, `pat: "Going forward, add a release note`) || strings.Contains(lp, "version number alone (G") {
		t.Fatalf("lesson prompt:\n%s", lp)
	}
	les, _ := m.row("demo", lessonKey)
	if strings.Contains(les.Summary, "(G") {
		t.Fatalf("tags left in:\n%s", les.Summary)
	}
	pre, _, _ := strings.Cut(les.Summary, "Universal lessons:")
	if !strings.Contains(pre, "copyable shell example") || !strings.Contains(pre, "release notes for user-facing changes") || strings.Contains(pre, "Going forward") {
		t.Fatalf("lesson:\n%s", les.Summary)
	}
}

func TestRedreamClearsPinnedRecords(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103")
	l := &rewriter{rows: []string{rowWithRules}, lesson: "Standing preferences:\n- none"}
	m, _ := NewMaintainer(st, l, Options{})
	m.Opt = m.Opt.v2Defaults()
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	if err := m.setPinned("demo", lessonKey, pinnedRules{Next: 1, Rules: []pinnedRule{{ID: 1, Rule: "old pooled rule", Sessions: []string{"x", "y", "z"}}}}); err != nil {
		t.Fatal(err)
	}
	l.rows = []string{"Recognize: work for Pat"}
	l.prompts = nil
	if _, err := m.Redream(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	for _, p := range l.prompts {
		if strings.Contains(p, "old pooled rule") {
			t.Fatalf("replay fed a pooled record from the old build:\n%s", p)
		}
	}
	// The replay starts from no records: at one and two sessions, no
	// rewrite is shown the rule pinned from three.
	for _, p := range l.prompts {
		if strings.Contains(p, "HISTORY (1 sessions") && strings.Contains(p, "PERSISTED RULES") {
			t.Fatalf("replay fed a record from the old build:\n%s", p)
		}
	}
}

// putRowEpisodes stores sessions for a row of the demo project, a day
// apart from day.
func putRowEpisodes(t *testing.T, st *store.FactStore, key string, day int, sessions ...string) {
	t.Helper()
	if err := st.EnsureView(); err != nil {
		t.Fatal(err)
	}
	var eps []store.ViewEpisode
	for i, s := range sessions {
		at := time.Date(2026, 4, day+i, 9, 0, 0, 0, time.UTC)
		eps = append(eps, store.ViewEpisode{Project: "demo", Session: s, First: at, Last: at, Digest: "digest of " + s, Keys: []string{key}})
	}
	if err := st.PutViewEpisodes(eps, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureViewRow("demo", key); err != nil {
		t.Fatal(err)
	}
}

func TestPinRulesKeepsCandidatesUntilTheyGatherEnoughSessions(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	m, _ := NewMaintainer(st, nil, Options{})
	var p pinnedRules
	m.pinRules(h, &p, rowWithRules)
	// Two sessions, and one (the other ids are not the row's): too few
	// to pin, kept as candidates.
	if len(p.Candidates) != 2 || !strings.Contains(p.Candidates[0].Rule, "under 50 characters") || strings.Join(p.Candidates[0].Sessions, ",") != "k-101,k-104" || strings.Join(p.Candidates[1].Sessions, ",") != "k-101" {
		t.Fatalf("candidates %+v", p.Candidates)
	}
	// A later rewrite cites the same rule from another session: the
	// sessions add up across rewrites and the rule is pinned.
	m.pinRules(h, &p, "Standing rules:\n- Inferred: commit subjects stay under 50 characters (k-102)")
	if len(p.Candidates) != 1 || len(p.Rules) != 2 || strings.Join(p.Rules[1].Sessions, ",") != "k-101,k-102,k-104" || p.Rules[1].ID != 2 {
		t.Fatalf("not promoted: rules %+v candidates %+v", p.Rules, p.Candidates)
	}
}

// poolRows sets up two rows that each infer the runnable-example rule
// from too few sessions to pin alone, in different words, and a third
// whose rule is unrelated.
func poolRows(t *testing.T, st *store.FactStore) {
	t.Helper()
	putRowEpisodes(t, st, "project:quill", 1, "q-1", "q-2", "q-3")
	putRowEpisodes(t, st, "project:anvil", 10, "a-1", "a-2")
	putRowEpisodes(t, st, "project:spool", 20, "s-1")
	rows := map[string]string{
		"project:quill": "Recognize: quill library work\nStanding rules:\n- Inferred: new public APIs get a copy-paste runnable doc example (q-1, q-3)\nWhat works:\n- small commits",
		"project:anvil": "Recognize: anvil CLI\nStanding rules:\n- CLI docs need a copyable usage snippet for each new flag (inferred; a-2)\n- Inferred: tabs, not spaces (a-1)",
		"project:spool": "Recognize: spool\nStanding rules:\n- Inferred: retries back off exponentially (s-1)",
	}
	for k, v := range rows {
		if err := st.SetViewSummary("demo", k, v, nil, true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLessonsPoolCandidatesAcrossRows(t *testing.T) {
	st := openStore(t)
	poolRows(t, st)
	l := &rewriter{lesson: "Standing preferences:\n- runnable examples (G1)\nUniversal lessons:\n- test first"}
	m, _ := NewMaintainer(st, l, Options{})
	m.Opt = m.Opt.v2Defaults()
	rows, _ := st.ViewRows("demo")
	hs, _ := m.histories()

	// Without a grouping, no rule has three sessions behind it.
	pins, err := m.lessonPins("demo", rows, hs)
	if err != nil || len(pins) != 0 {
		t.Fatalf("pins %v %v", pins, err)
	}
	var pp string
	for _, p := range l.prompts {
		if strings.Contains(p, "same standing rule") {
			pp = p
		}
	}
	if !strings.Contains(pp, "[project:anvil; inferred] CLI docs need a copyable usage snippet") || strings.Contains(pp, "Recognize") {
		t.Fatalf("pooling prompt:\n%s", pp)
	}

	// The grouping call merges the two wordings; their sessions pool
	// to three, past the threshold, and the rule carries the call's
	// wording. A group naming an unknown number is ignored.
	var n1, n2 int
	for _, line := range strings.Split(pp, "\n") {
		var n int
		if _, err := fmt.Sscanf(line, "%d ", &n); err != nil {
			continue
		}
		if strings.Contains(line, "copy-paste runnable") {
			n1 = n
		}
		if strings.Contains(line, "copyable usage snippet") {
			n2 = n
		}
	}
	l.pool = fmt.Sprintf(`{"groups":[{"ids":[%d,%d],"rule":"New public APIs and flags get a copy-paste runnable example in the docs."},{"ids":[99,1],"rule":"x"}]}`, n1, n2)
	pins, err = m.lessonPins("demo", rows, hs)
	if err != nil || len(pins) != 1 {
		t.Fatalf("pins %v %v", pins, err)
	}
	if got := pins[0].line(1); got != "- New public APIs and flags get a copy-paste runnable example in the docs. (G1) [project:anvil, project:quill; 3 sessions; latest 2026-04-11]" {
		t.Fatalf("pin line %q", got)
	}
	// The lesson row keeps the pooled rule as a record, with the pooled
	// sessions and its members; the rows' own records are untouched.
	p, _ := m.pinned("demo", lessonKey)
	if len(p.Rules) != 1 || strings.Join(p.Rules[0].Sessions, ",") != "a-2,q-1,q-3" || len(p.Rules[0].Members) != 2 {
		t.Fatalf("pooled records %+v", p.Rules)
	}
	if q, _ := m.pinned("demo", "project:quill"); len(q.Rules) != 0 {
		t.Fatalf("row records %+v", q.Rules)
	}
	// The next lesson write keeps it without the call's help, and folds
	// its members back in rather than listing them again.
	l.pool = ""
	pins, _ = m.lessonPins("demo", rows, hs)
	if len(pins) != 1 || len(pins[0].sessions) != 3 || !strings.HasPrefix(pins[0].text, "New public APIs and flags") {
		t.Fatalf("pins after pooling %+v", pins)
	}
	if got := pins[0].line(1); !strings.Contains(got, "[project:anvil, project:quill; 3 sessions") {
		t.Fatalf("pin line %q", got)
	}
}

func TestLessonPinsListAStatedRuleOnce(t *testing.T) {
	st := openStore(t)
	putRowEpisodes(t, st, "project:quill", 1, "q-1")
	putRowEpisodes(t, st, "project:anvil", 10, "a-1")
	early := store.ViewException{FactID: "f1", Kind: "preference", Who: "pat", Text: "Going forward, add a changelog entry.", Timestamp: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)}
	late := store.ViewException{FactID: "f2", Kind: "preference", Who: "pat", Text: "Going forward, add a changelog entry for each change.", Timestamp: time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)}
	addFact(t, st, "f1", early.Text, types.SourceUser, "q-1", early.Timestamp)
	addFact(t, st, "f2", late.Text, types.SourceUser, "a-1", late.Timestamp)
	if err := st.PutViewEpisodes(nil, []store.ViewUpdate{
		{Project: "demo", Key: "project:quill", Exceptions: []store.ViewException{early}},
		{Project: "demo", Key: "project:anvil", Exceptions: []store.ViewException{late}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	m, _ := NewMaintainer(st, &rewriter{}, Options{})
	rows, _ := st.ViewRows("demo")
	hs, _ := m.histories()
	pins, err := m.lessonPins("demo", rows, hs)
	if err != nil || len(pins) != 1 {
		t.Fatalf("pins %+v %v", pins, err)
	}
	if got := pins[0].line(1); !strings.Contains(got, `pat: "Going forward, add a changelog entry for each change."`) || !strings.Contains(got, "stated 2 times; latest 2026-04-10") {
		t.Fatalf("pin %q", got)
	}
}

func TestEnforceLessonPinsPutsMissingRulesAtTheSectionHead(t *testing.T) {
	pins := []*lessonPin{
		{text: "Keep commit subjects under 50 characters", rows: []string{"person:pat"}, sessions: map[string]bool{"a": true, "b": true, "c": true}, last: "2026-04-03"},
		{text: "New public APIs get a runnable doc example", rows: []string{"project:quill"}, sessions: map[string]bool{"a": true, "b": true, "c": true}, last: "2026-04-03"},
		{text: "Retries back off exponentially", rows: []string{"project:spool"}, sessions: map[string]bool{"a": true, "b": true, "c": true}, last: "2026-04-03"},
	}
	text := "Standing preferences:\n**Pat**\n- subjects stay short (G1)\n**Acme**\n- invoices in EUR\n- new public APIs get a runnable doc example in the README\nUniversal lessons:\n- test first"
	got, back := enforceLessonPins(text, pins)
	// G1 is tagged and G2 restated in other words: only G3 goes back,
	// under the section label, not under the last sub-heading.
	want := "Standing preferences:\n- Retries back off exponentially [project:spool; 3 sessions; latest 2026-04-03]\n**Pat**\n- subjects stay short\n"
	if !strings.HasPrefix(got, want) || strings.Count(got, "runnable") != 1 || back != 1 {
		t.Fatalf("got:\n%s", got)
	}
	// A text with no such section gets one at the top.
	got, _ = enforceLessonPins("Universal lessons:\n- test first", pins[2:])
	if !strings.HasPrefix(got, "Standing preferences:\n- Retries back off") {
		t.Fatalf("got:\n%s", got)
	}
}

func TestLessonMergeAloneCarriesPinnedRules(t *testing.T) {
	st := openStore(t)
	h := putEpisodes(t, st, "k-101", "k-102", "k-103", "k-104")
	l := &rewriter{rows: []string{rowWithRules}, lesson: "Standing preferences:\n- partial\nUniversal lessons:\n- test first"}
	m, _ := NewMaintainer(st, l, Options{})
	m.Opt = m.Opt.v2Defaults()
	if err := m.dreamRow(h); err != nil {
		t.Fatal(err)
	}
	// A second, long row forces the lesson into two groups and a merge.
	putRowEpisodes(t, st, "project:quill", 1, "q-1")
	if err := st.SetViewSummary("demo", "project:quill", "Recognize: quill\nFacts:\n- "+strings.Repeat("quill fact ", 400), nil, true); err != nil {
		t.Fatal(err)
	}
	m.Opt.DreamChars = 4500
	l.prompts = nil
	if err := m.writeLessonRow("demo", lessonKey, lessonPrompt, "Standing preferences; Universal lessons", 100, true); err != nil {
		t.Fatal(err)
	}
	var partials, merges int
	for _, p := range l.prompts {
		switch {
		case strings.Contains(p, "cross-cutting lessons"):
			partials++
			if strings.Contains(p, "PERSISTED RULES") {
				t.Fatalf("a partial set was shown the persisted rules:\n%s", p)
			}
		case strings.Contains(p, "partial lesson sets"):
			merges++
			if !strings.Contains(p, "(G1) [person:pat; 3 sessions") || !strings.HasSuffix(p, "Reply with the combined lessons only.") {
				t.Fatalf("merge not shown the persisted rules:\n%s", p)
			}
		}
	}
	if partials != 2 || merges != 1 {
		t.Fatalf("%d partials, %d merges", partials, merges)
	}
}
