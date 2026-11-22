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
	CheckRaw(l, []types.Fact{{ID: "u", Source: types.SourceUser, Content: longWith("Lena is on a PIP.")}}, "r", "team", nil, nil)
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

// A redacted draft that doesn't start at the person's request is left
// to review, as drafts are: no extra model call.
func TestScanRedactedDraftWithoutRequestIsNotChecked(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, draftHRRules)
	seedSession(t, dbPath, "", "Lena Fischer is on a PIP, keep that between us. Fix TestSearchRank?", "Fixed: each subtest gets its own temp dir.")
	nameOnly := func(s string) string { return strings.ReplaceAll(s, "Lena Fischer", "[person]") }
	l := newFormLLM(redactHRNom, nameOnly)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range l.called() {
		if strings.HasPrefix(c, "check:") {
			t.Errorf("a draft with no request in its span was checked: %v", l.called())
		}
	}
	if len(res.Nominations) != 1 {
		t.Errorf("want the draft staged: %+v", res)
	}
}
