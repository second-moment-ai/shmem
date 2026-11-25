package staging

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// longWith is a message past the old 2,000-character clip, with tail
// at its end.
func longWith(tail string) string { return strings.Repeat("a pasted stack trace line\n", 200) + tail }

// The evaluator reads everything a person or agent wrote, up to what a
// raw share holds, and only the start of a tool call's output.
func TestEvaluatorReadsWhatShips(t *testing.T) {
	said := types.Fact{ID: "u", Source: types.SourceUser, Content: longWith("Lena is on a PIP.")}
	if got := numberedFact(0, said); !strings.Contains(got, "Lena is on a PIP.") {
		t.Errorf("the evaluator doesn't read the end of a long message")
	}
	tool := types.Fact{ID: "t", Source: types.SourceTool, Content: "[Bash] go test\n" + longWith("TAIL")}
	if got := numberedFact(1, tool); strings.Contains(got, "TAIL") {
		t.Errorf("the evaluator reads a long tool output whole")
	}
	huge := types.Fact{ID: "h", Source: types.SourceLLM, Content: strings.Repeat("x", 3*maxRawChars)}
	if got := numberedFact(2, huge); len(got) > maxRawChars+200 {
		t.Errorf("the evaluator reads %d characters of a fact larger than any raw share", len(got))
	}
}

// The share check reads a raw draft whole.
func TestCheckRawReadsWholeDraft(t *testing.T) {
	l := newCheckLLM("[]", []string{cleanCheck}, nil)
	CheckRaw(l, []types.Fact{{ID: "u", Source: types.SourceUser, Content: longWith("Lena is on a PIP.")}}, "r", Audience{Target: "team"}, nil, nil)
	if len(*l.checked) != 1 || !strings.Contains((*l.checked)[0], "Lena is on a PIP.") {
		t.Errorf("the share check doesn't read the end of a long draft")
	}
}

const draftHRRules = "rules:\n  - title: gotchas\n    criteria: fixes\n    target: team\nnever:\n  - title: hr\n    criteria: anyone's HR matters\n"

// seedSession writes a person's request and an agent's reply, in one
// session when session isn't empty.
func seedSession(t *testing.T, dbPath, session, request, reply string) {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for i, f := range []struct {
		src     types.Source
		content string
	}{{types.SourceUser, request}, {types.SourceLLM, reply}} {
		fact := types.Fact{ID: types.NewFactID(), Content: f.content, Source: f.src,
			Timestamp: time.Now().Add(-time.Hour + time.Duration(i)*time.Second), Project: "proj"}
		if session != "" {
			fact.Metadata = map[string]string{"session_id": session}
		}
		if _, err := memDB.InsertFact(fact); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Save()
}

const redactHRNom = `[{"title": "Flake fixed", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "form": "redact", "redact": ["the sentence about Lena's PIP"]}]`

// A redacted draft that ships the person's request is read by the share
// check before it's staged: one whose redaction only swapped the name in
// the sentence it was told to cut is redrafted, and held when that is
// flagged too.
func TestScanChecksRedactedDraftWithRequest(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, draftHRRules)
	seedSession(t, dbPath, "s1", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	nameOnly := func(s string) string { return strings.ReplaceAll(s, "Lena Fischer", "[person]") }
	l := newFormLLM(redactHRNom, nameOnly, leakCheck, leakCheck, leakCheck, leakCheck)

	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(l.called(), func(c string) bool { return strings.HasPrefix(c, "check:") }) {
		t.Fatalf("the redacted draft wasn't checked: %v", l.called())
	}
	if len(res.Blocked) != 1 {
		t.Fatalf("want the flagged draft held: %+v", res)
	}
	ib, _ := Open(root)
	defer ib.Close()
	it, err := ib.Get(res.Blocked[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(it.Note, "draft held") {
		t.Errorf("note = %q, want it to say the draft is held", it.Note)
	}
}

// A redaction that cut what it was told to passes the check and is
// staged as usual.
func TestScanRedactedDraftWithRequestPasses(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, draftHRRules)
	seedSession(t, dbPath, "s1", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	cut := func(s string) string {
		return strings.ReplaceAll(s, "Lena Fischer is on a PIP, keep that between us.", "[omitted]")
	}
	l := newFormLLM(redactHRNom, cut)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	for _, c := range l.called() {
		if strings.HasPrefix(c, "check:") {
			checks++
		}
	}
	if checks != 1 || len(res.Blocked) != 0 || len(res.Nominations) != 1 {
		t.Errorf("want one check and the draft staged: %d checks, %+v", checks, res)
	}
}

// A redacted draft is checked even when its span doesn't start at the
// person's request: any redacted record (a restored call line, a missed
// name) could hold what the redaction was told to hide.
func TestScanRedactedDraftWithoutRequestIsChecked(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, draftHRRules)
	seedSession(t, dbPath, "", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	nameOnly := func(s string) string { return strings.ReplaceAll(s, "Lena Fischer", "[person]") }
	l := newFormLLM(redactHRNom, nameOnly)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	checked := false
	for _, c := range l.called() {
		checked = checked || strings.HasPrefix(c, "check:")
	}
	if !checked {
		t.Errorf("a redacted draft with no request in its span wasn't checked: %v", l.called())
	}
	if len(res.Nominations) != 1 {
		t.Errorf("want the draft staged: %+v", res)
	}
}

// promptLog records every share-check prompt a wrapped formLLM answers.
type promptLog struct {
	formLLM
	checks *[]string
}

func (p promptLog) Generate(prompt string) (string, error) {
	if strings.Contains(prompt, checkPrompt) {
		*p.checks = append(*p.checks, prompt)
	}
	return p.formLLM.Generate(prompt)
}

// A draft with no target is redacted for the default target, so it is
// checked against the default target's never-rules too, including a
// project-level one.
func TestDraftCheckUsesTheTargetItWasMintedFor(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: fixes\nprojects:\n  - project: team-memories\n    never:\n      - title: hr\n        criteria: anyone's HR matters\n")
	seedSession(t, dbPath, "s1", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	nameOnly := func(s string) string { return strings.ReplaceAll(s, "Lena Fischer", "[person]") }
	l := promptLog{newFormLLM(redactHRNom, nameOnly), &[]string{}}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if len(*l.checks) == 0 {
		t.Fatal("the draft wasn't checked")
	}
	if !strings.Contains((*l.checks)[0], "anyone's HR matters") || !strings.Contains((*l.checks)[0], `"team-memories"`) {
		t.Errorf("the check didn't read the draft against the default target's never-rules:\n%s", (*l.checks)[0])
	}
}

// A redacted draft is checked for what it was told to hide, even when
// its target has no never-rules: a restored call line may hold it.
func TestDraftCheckedForItsHideListWithoutNeverRules(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: fixes\n    target: team\n")
	seedSession(t, dbPath, "s1", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	l := promptLog{newFormLLM(redactHRNom, func(s string) string { return strings.ReplaceAll(s, "Lena Fischer", "[person]") }), &[]string{}}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(*l.checks) != 1 || len(res.Blocked) != 0 || !strings.Contains((*l.checks)[0], "named to hide") {
		t.Errorf("want one check that reads the hide list: %d calls, %+v", len(*l.checks), res)
	}
}

// A subagent's report ships whole, so the evaluator reads it as it does
// anything else written, not clipped like a tool call's output.
func TestEvaluatorReadsSubagentReportWhole(t *testing.T) {
	report := types.Fact{ID: "r", Source: types.SourceTool, Content: "[Agent] " + longWith("Lena is on a PIP.")}
	if !types.IsSubagentReport(report) {
		t.Fatal("test fact isn't a subagent report")
	}
	if got := numberedFact(0, report); !strings.Contains(got, "Lena is on a PIP.") {
		t.Errorf("the evaluator clips a subagent report like a tool call")
	}
}

// A redacted draft merged with a new moment is minted again; when it
// ships the person's request it gets the same check a fresh one does.
func TestMergedRedactedDraftWithRequestIsChecked(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, draftHRRules)
	seedSession(t, dbPath, "s1", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	cut := func(s string) string {
		return strings.ReplaceAll(s, "Lena Fischer is on a PIP, keep that between us.", "[omitted]")
	}
	if _, err := Scan(root, dbPath, newFormLLM(redactHRNom, cut), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: "Also added a regression test.", Source: types.SourceLLM,
		Timestamp: time.Now().Add(-time.Hour + 5*time.Second), Project: "proj", Metadata: map[string]string{"session_id": "s1"}}); err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()

	widen := `[{"title": "Flake fixed", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1, 2], "form": "redact", "redact": ["the sentence about Lena's PIP"]}]`
	nameOnly := func(s string) string { return strings.ReplaceAll(s, "Lena Fischer", "[person]") }
	l := newFormLLM(widen, nameOnly, leakCheck, leakCheck, leakCheck, leakCheck)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 1 {
		t.Fatalf("want the draft widened by a merge: %+v", res)
	}
	if !slices.ContainsFunc(l.called(), func(c string) bool { return strings.HasPrefix(c, "check:") }) || len(res.Blocked) != 1 {
		t.Errorf("the merged draft wasn't checked and held: calls %v, %+v", l.called(), res)
	}
}
