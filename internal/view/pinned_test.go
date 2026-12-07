package view

import (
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
	l.rows = []string{"Recognize: work for Pat"}
	l.prompts = nil
	if _, err := m.Redream(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	// The replay starts from no records: at one and two sessions, no
	// rewrite is shown the rule pinned from three.
	for _, p := range l.prompts {
		if strings.Contains(p, "HISTORY (1 sessions") && strings.Contains(p, "PERSISTED RULES") {
			t.Fatalf("replay fed a record from the old build:\n%s", p)
		}
	}
}
