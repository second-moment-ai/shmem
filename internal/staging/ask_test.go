package staging

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// askWindow is a window of two interleaved sessions:
//
//	0 user s1   1 llm s1   2 user s2   3 tool s1   4 llm s1   5 llm (no session)
func askWindow() []types.Fact {
	mk := func(id string, src types.Source, session string) types.Fact {
		f := types.Fact{ID: types.FactID(id), Source: src, Project: "p", Content: id}
		if session != "" {
			f.Metadata = map[string]string{"session_id": session}
		}
		return f
	}
	return []types.Fact{
		mk("ask", types.SourceUser, "s1"), mk("reply", types.SourceLLM, "s1"),
		mk("other-ask", types.SourceUser, "s2"), mk("run", types.SourceTool, "s1"),
		mk("done", types.SourceLLM, "s1"), mk("loose", types.SourceLLM, ""),
	}
}

func nom(ids ...string) Nomination { return Nomination{SourceIDs: ids, Project: "p", Title: "t"} }

func TestStartAtAsk(t *testing.T) {
	facts := askWindow()
	for _, tc := range []struct {
		name    string
		noms    []Nomination
		claimed map[string]bool
		want    [][]string
	}{
		{"extends to the same session's ask, past another session's",
			[]Nomination{nom("run", "done")}, nil, [][]string{{"ask", "run", "done"}}},
		{"already starts with the person",
			[]Nomination{nom("ask", "done")}, nil, [][]string{{"ask", "done"}}},
		{"no session id: nothing to match",
			[]Nomination{nom("loose")}, nil, [][]string{{"loose"}}},
		{"claimed by another nomination or share",
			[]Nomination{nom("run", "done")}, map[string]bool{"ask": true}, [][]string{{"run", "done"}}},
		{"part of another moment in this scan",
			[]Nomination{nom("ask", "reply"), nom("run", "done")}, nil, [][]string{{"ask", "reply"}, {"run", "done"}}},
		{"two moments after one ask: the first takes it",
			[]Nomination{nom("reply"), nom("run", "done")}, nil, [][]string{{"ask", "reply"}, {"run", "done"}}},
		{"one moment aimed at two targets: both extended",
			[]Nomination{nom("run", "done"), nom("run", "done")}, nil, [][]string{{"ask", "run", "done"}, {"ask", "run", "done"}}},
	} {
		got := startAtAsk(tc.noms, facts, tc.claimed, nil)
		for i, want := range tc.want {
			if !slices.Equal(got[i].SourceIDs, want) {
				t.Errorf("%s: nomination %d = %v, want %v", tc.name, i, got[i].SourceIDs, want)
			}
		}
	}

	// A note an agent wrote with add_memory is the user's in source but
	// not a prompt: it is passed over, even when the span starts with it.
	withNote := append([]types.Fact{}, facts[:3]...)
	withNote = append(withNote, types.Fact{ID: "note", Source: types.SourceUser, Project: "p",
		Metadata: map[string]string{"session_id": "s1", "capture": "add_memory"}})
	withNote = append(withNote, facts[3:]...)
	for _, n := range [][]string{{"run", "done"}, {"note", "run"}} {
		if got := startAtAsk([]Nomination{nom(n...)}, withNote, nil, nil); got[0].SourceIDs[0] != "ask" {
			t.Errorf("span %v: extended to %v, want the typed ask", n, got[0].SourceIDs)
		}
	}
	// The same for a note marked under the new name of the key alone, as
	// a release after the legacy name is dropped writes it.
	withNote[3].Metadata = map[string]string{"session_id": "s1", types.MetaCapture: "add_memory"}
	for _, n := range [][]string{{"run", "done"}, {"note", "run"}} {
		if got := startAtAsk([]Nomination{nom(n...)}, withNote, nil, nil); got[0].SourceIDs[0] != "ask" {
			t.Errorf("span %v, shmem_capture: extended to %v, want the typed ask", n, got[0].SourceIDs)
		}
	}

	// A span already part of a nomination or share is left alone, so the
	// scan's duplicate checks still recognize it.
	if got := startAtAsk([]Nomination{nom("run", "done")}, facts, map[string]bool{"done": true}, nil); len(got[0].SourceIDs) != 2 {
		t.Errorf("a claimed span was extended: %v", got[0].SourceIDs)
	}

	other := nom("run", "done")
	other.Project = "q"
	if got := startAtAsk([]Nomination{other}, facts, nil, nil); len(got[0].SourceIDs) != 2 {
		t.Errorf("an ask from another project must not be added: %v", got[0].SourceIDs)
	}
}

// In a real scan, the nomination gains the ask, and an ask the user
// already discarded (in another nomination) is left out without
// dropping the nomination.
func TestScanStartsSpanAtAsk(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, src := range []types.Source{types.SourceUser, types.SourceLLM, types.SourceLLM} {
		id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: string(src) + " says something",
			Source: src, Timestamp: time.Now().Add(time.Duration(i-60) * time.Minute), Project: "proj",
			Metadata: map[string]string{"session_id": "s1"}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(id))
	}
	memDB.Save()
	memDB.Close()

	l := scanLLM{nomination: `[{"title": "The gotcha", "summary": "s", "rule": "gotchas", "fact_indices": [1, 2], "form": "raw"}]`}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	if len(pending) != 1 || !slices.Equal(pending[0].SourceIDs, ids) {
		ib.Close()
		t.Fatalf("want one nomination spanning the ask and both replies %v, got %+v", ids, pending)
	}

	// Discard it, then scan a new moment after the same ask: the ask is
	// the discarded item's, so the new nomination goes ahead without it.
	if err := ib.SetStatus(pending[0].ID, StatusDiscarded, ""); err != nil {
		t.Fatal(err)
	}
	ib.Close()
	memDB, _ = db.Open(dbPath, llm.NewMockLLM(), nil)
	late, _ := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: "llm follows up", Source: types.SourceLLM,
		Timestamp: time.Now().Add(-50 * time.Minute), Project: "proj", Metadata: map[string]string{"session_id": "s1"}})
	memDB.Save()
	memDB.Close()
	l = scanLLM{nomination: `[{"title": "Follow-up", "summary": "s", "rule": "gotchas", "fact_indices": [3], "form": "raw"}]`}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ = Open(root)
	pending, _ = ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || !slices.Equal(pending[0].SourceIDs, []string{string(late)}) {
		t.Fatalf("want the follow-up nominated alone, got %+v", pending)
	}
}

// A moment already shared without its ask, picked again by a later
// scan, is still recognized as a duplicate: it isn't extended into a
// new nomination.
func TestScanSharedSpanIsNotExtended(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, src := range []types.Source{types.SourceUser, types.SourceLLM, types.SourceLLM} {
		id, _ := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: string(src) + " says something",
			Source: src, Timestamp: time.Now().Add(time.Duration(i-60) * time.Minute), Project: "proj",
			Metadata: map[string]string{"session_id": "s1"}})
		ids = append(ids, string(id))
	}
	memDB.Save()
	memDB.Close()
	ib, _ := Open(root)
	if _, err := ib.Add(Item{ID: "n-old", Title: "old", Rule: "gotchas", SourceIDs: ids[1:], Status: StatusShared}); err != nil {
		t.Fatal(err)
	}
	ib.Close()

	l := scanLLM{nomination: `[{"title": "Again", "summary": "s", "rule": "gotchas", "fact_indices": [1, 2], "form": "raw"}]`}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ = Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 0 {
		t.Fatalf("the shared moment came back as %+v", pending)
	}
}

// A request joins a nomination only when allow says it may, and a
// moment aimed at several targets takes it only when all of them allow.
func TestStartAtAskAsksAllow(t *testing.T) {
	facts := askWindow()
	refuse := func(types.Fact, Nomination) bool { return false }
	if got := startAtAsk([]Nomination{nom("run", "done")}, facts, nil, refuse); !slices.Equal(got[0].SourceIDs, []string{"run", "done"}) {
		t.Errorf("refused request was added: %v", got[0].SourceIDs)
	}
	var asked []string
	accept := func(ask types.Fact, n Nomination) bool {
		asked = append(asked, string(ask.ID)+"→"+n.Rule)
		return true
	}
	if got := startAtAsk([]Nomination{nom("run", "done")}, facts, nil, accept); !slices.Equal(got[0].SourceIDs, []string{"ask", "run", "done"}) {
		t.Errorf("allowed request was not added: %v", got[0].SourceIDs)
	}
	if !slices.Equal(asked, []string{"ask→"}) {
		t.Errorf("allow called with %v, want the request once", asked)
	}

	a, b := nom("run", "done"), nom("run", "done")
	a.Rule, b.Rule = "to-team", "to-public"
	onlyTeam := func(_ types.Fact, n Nomination) bool { return n.Rule == "to-team" }
	got := startAtAsk([]Nomination{a, b}, facts, nil, onlyTeam)
	for _, n := range got {
		if !slices.Equal(n.SourceIDs, []string{"run", "done"}) {
			t.Errorf("%s extended though a sibling refused the request: %v", n.Rule, n.SourceIDs)
		}
	}
}

const askCheckRules = `never:
  - title: hr
    criteria: anyone's performance reviews or HR matters
rules:
  - title: drafted
    criteria: fixes
    target: team
  - title: shared
    criteria: fixes
    mode: share
    target: team
  - title: unaimed
    criteria: fixes
`

// requestAllowed reads a request on its own against the never-rules
// unless the share check will read the whole span anyway.
func TestRequestAllowed(t *testing.T) {
	cfg, err := ParseRules([]byte(askCheckRules))
	if err != nil {
		t.Fatal(err)
	}
	ask := types.Fact{ID: "ask", Source: types.SourceUser, Project: "p", Content: "Priya is on a PIP; fix the flaky test"}
	n := func(rule string) Nomination { return Nomination{Rule: rule, Project: "p"} }
	for _, tc := range []struct {
		name, rule string
		verdicts   []string
		want       bool
		calls      int
	}{
		{"share mode is checked too: routing can still turn it into a draft", "shared", []string{flaggedAsk}, false, 1},
		{"draft, clean", "drafted", []string{cleanAsk}, true, 1},
		{"draft, flagged", "drafted", []string{flaggedAsk}, false, 1},
		{"draft, unreadable twice", "drafted", []string{"no json", "still none"}, false, 2},
		{"unaimed draft is checked too", "unaimed", []string{flaggedAsk}, false, 1},
	} {
		l := newCheckLLM("[]", tc.verdicts, nil)
		if got := requestAllowed(sharing.Publisher{}, l, cfg)(ask, n(tc.rule)); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
		if calls := len(*l.checked); calls != tc.calls {
			t.Errorf("%s: %d check calls, want %d", tc.name, calls, tc.calls)
		}
		for _, p := range *l.checked {
			if !strings.Contains(p, "Priya is on a PIP") || !strings.Contains(p, "HR matters") {
				t.Errorf("%s: the check didn't read the request against the never-rules:\n%s", tc.name, p)
			}
		}
	}

	long := ask
	long.Content = strings.Repeat("a stack trace line\n", 500) + "Also, Priya is on a PIP."
	l0 := newCheckLLM("[]", []string{cleanAsk}, nil)
	if requestAllowed(sharing.Publisher{}, l0, cfg)(long, n("drafted")) || len(*l0.checked) != 0 {
		t.Error("a request longer than the check reads must be left out, unchecked")
	}

	none, _ := ParseRules([]byte("rules:\n  - title: drafted\n    criteria: fixes\n    target: team\n"))
	l := newCheckLLM("[]", nil, nil)
	if !requestAllowed(sharing.Publisher{}, l, none)(ask, n("drafted")) || len(*l.checked) != 0 {
		t.Error("with no never-rules the request should be added without a check")
	}
}

const (
	cleanAsk   = `{"rule": "none", "leaks": [], "confidence": 0.9, "reason": "a plain request"}`
	flaggedAsk = `{"rule": "none", "leaks": ["hr"], "confidence": 0.2, "reason": "names an HR matter"}`
)

// Two moments one request began both start at it; only the first keeps
// it, so sharing the request doesn't merge them. Nominations of the
// same moment aimed at different targets keep it alike.
func TestOneMomentPerRequest(t *testing.T) {
	facts := askWindow()
	a, b := nom("ask", "reply"), nom("ask", "run", "done")
	got := oneMomentPerRequest([]Nomination{a, b}, facts, nil)
	if !slices.Equal(got[0].SourceIDs, []string{"ask", "reply"}) || !slices.Equal(got[1].SourceIDs, []string{"run", "done"}) {
		t.Errorf("two moments: %v, %v", got[0].SourceIDs, got[1].SourceIDs)
	}
	s1, s2 := nom("ask", "run", "done"), nom("ask", "run", "done")
	s1.Rule, s2.Rule = "to-team", "to-public"
	got = oneMomentPerRequest([]Nomination{s1, s2}, facts, nil)
	for _, n := range got {
		if !slices.Equal(n.SourceIDs, []string{"ask", "run", "done"}) {
			t.Errorf("sibling %s lost the request: %v", n.Rule, n.SourceIDs)
		}
	}
	// startAtAsk then can't hand the request to the second moment.
	got = startAtAsk(oneMomentPerRequest([]Nomination{nom("ask", "reply"), nom("ask", "run", "done")}, facts, nil), facts, nil, nil)
	if !slices.Equal(got[1].SourceIDs, []string{"run", "done"}) {
		t.Errorf("second moment got the request back: %v", got[1].SourceIDs)
	}
	// A request an earlier nomination already holds stays out.
	got = oneMomentPerRequest([]Nomination{nom("ask", "run", "done")}, facts, map[string]bool{"ask": true})
	if !slices.Equal(got[0].SourceIDs, []string{"run", "done"}) {
		t.Errorf("claimed request kept: %v", got[0].SourceIDs)
	}
}

// In a real scan, two moments the evaluator starts at the same request
// stay two nominations, and after one is discarded, a new moment
// started at that request goes ahead without it.
func TestScanTwoMomentsOneRequest(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, src := range []types.Source{types.SourceUser, types.SourceLLM, types.SourceLLM, types.SourceLLM} {
		id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: fmt.Sprintf("%s says thing %d", src, i),
			Source: src, Timestamp: time.Now().Add(time.Duration(i-60) * time.Minute), Project: "proj",
			Metadata: map[string]string{"session_id": "s1"}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(id))
	}
	memDB.Save()
	memDB.Close()

	l := scanLLM{nomination: `[{"title": "One", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "form": "raw"},
		{"title": "Two", "summary": "s", "rule": "gotchas", "fact_indices": [0, 2], "form": "raw"}]`}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	if len(pending) != 2 {
		ib.Close()
		t.Fatalf("want two nominations, got %d: %+v", len(pending), pending)
	}
	for _, it := range pending {
		if err := ib.SetStatus(it.ID, StatusDiscarded, ""); err != nil {
			t.Fatal(err)
		}
	}
	ib.Close()

	l = scanLLM{nomination: `[{"title": "Three", "summary": "s", "rule": "gotchas", "fact_indices": [0, 3], "form": "raw"}]`}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ = Open(root)
	pending, _ = ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || !slices.Equal(pending[0].SourceIDs, []string{ids[3]}) {
		t.Fatalf("want the new moment nominated without the discarded request, got %+v", pending)
	}
}

// A rule with no target mints for the default target, so the evaluator
// and the request check read that target's never-rules too, including
// one set only on the default target's project.
const defaultTargetNeverRules = `rules:
  - title: gotchas
    criteria: fixes
projects:
  - project: team-memories
    never:
      - title: hr
        criteria: anyone's HR matters
`

func TestEvaluatorNeverIncludesDefaultTarget(t *testing.T) {
	cfg, err := ParseRules([]byte(defaultTargetNeverRules))
	if err != nil {
		t.Fatal(err)
	}
	rules := cfg.aimedRulesFor("p")
	got := evaluatorNever(cfg, rules)
	if !slices.ContainsFunc(got, func(r Rule) bool { return r.Title == "hr" && r.Target == "team-memories" }) {
		t.Errorf("evaluator never-rules = %+v, want the default target's hr rule", got)
	}
}

func TestRequestAllowedReadsDefaultTargetNever(t *testing.T) {
	cfg, err := ParseRules([]byte(defaultTargetNeverRules))
	if err != nil {
		t.Fatal(err)
	}
	ask := types.Fact{ID: "ask", Source: types.SourceUser, Project: "p", Content: "Kwame is on a PIP; fix the requeue test"}
	l := newCheckLLM("[]", []string{flaggedAsk}, nil)
	if requestAllowed(sharing.Publisher{}, l, cfg)(ask, Nomination{Rule: "gotchas", Project: "p"}) {
		t.Error("a request breaking the default target's never-rule was allowed")
	}
	if len(*l.checked) != 1 || !strings.Contains((*l.checked)[0], "anyone's HR matters") {
		t.Errorf("the check didn't read the default target's never-rules: %d calls", len(*l.checked))
	}
}
