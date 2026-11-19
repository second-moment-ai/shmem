package staging

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// redactPrompt marks a redaction call (tests route on it).
const redactPrompt = "You redact a passage before it is shared"

// formLLM answers the evaluator with a scripted nomination, each
// redaction by applying redact to the passage it was given, each
// narration with narrated, and each share check with the next
// scripted verdict (clean once they run out). It records the calls.
type formLLM struct {
	scriptedLLM
	nomination string
	redact     func(string) string
	narrated   string
	mu         *sync.Mutex
	checks     *[]string
	calls      *[]string // "redact", "narrate", "check:<draft>"
}

func newFormLLM(nomination string, redact func(string) string, checks ...string) formLLM {
	return formLLM{nomination: nomination, redact: redact,
		narrated: "TITLE: Narrated account\n\nUser asked for a fix.\nAgent made it.",
		mu:       &sync.Mutex{}, checks: &checks, calls: &[]string{}}
}

func (f formLLM) Generate(prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(prompt, "ACTIVITY LOG"):
		return f.nomination, nil
	case strings.Contains(prompt, checkPrompt):
		_, draft, _ := strings.Cut(prompt, "\nDRAFT:\n")
		*f.calls = append(*f.calls, "check:"+draft)
		if len(*f.checks) == 0 {
			return cleanCheck, nil
		}
		v := (*f.checks)[0]
		*f.checks = (*f.checks)[1:]
		return v, nil
	case strings.Contains(prompt, redactPrompt):
		*f.calls = append(*f.calls, "redact")
		_, text, _ := strings.Cut(prompt, "\nTEXT:\n")
		text, _, _ = strings.Cut(text, "\n\nRespond with ONLY")
		return f.redact(text), nil
	default:
		*f.calls = append(*f.calls, "narrate")
		return f.narrated, nil
	}
}

func (f formLLM) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, *f.calls...)
}

func seedContents(t *testing.T, dbPath, project string, contents ...string) []types.FactID {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	var ids []types.FactID
	for i, c := range contents {
		id, err := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: c, Source: types.SourceUser,
			Timestamp: time.Now().Add(-time.Hour + time.Duration(i)*time.Second), Project: project,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	memDB.Save()
	return ids
}

func getFact(t *testing.T, dbPath, id string) *types.Fact {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	f, err := memDB.Get(types.FactID(id))
	if err != nil || f == nil {
		t.Fatalf("fact %s: %v", id, err)
	}
	return f
}

const (
	clientRules = "rules:\n  - title: wins\n    criteria: deals closed\nnever:\n  - title: clients\n    criteria: client names\n"
	clientSpan  = "Closed the pilot with Acme Corp today."
	redactNom   = `[{"title": "Pilot closed", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "redact", "redact": ["the client's name"]}]`
)

func hideAcme(s string) string { return strings.ReplaceAll(s, "Acme Corp", "[client]") }

func TestParseNominationsForm(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{`[{"title":"t","fact_indices":[0]}]`, FormRaw},
		{`[{"title":"t","fact_indices":[0],"distill":false}]`, FormRaw},
		{`[{"title":"t","fact_indices":[0],"distill":true}]`, FormNarrate},
		{`[{"title":"t","fact_indices":[0],"form":"redact","redact":["x"]}]`, FormRedact},
		{`[{"title":"t","fact_indices":[0],"form":"Raw","distill":true}]`, FormRaw},
		{`[{"title":"t","fact_indices":[0],"form":"summarize"}]`, FormNarrate},
	} {
		noms, err := parseNominations(tc.out)
		if err != nil || len(noms) != 1 || noms[0].Form != tc.want {
			t.Errorf("parseNominations(%s) = %+v, %v; want form %q", tc.out, noms, err, tc.want)
		}
	}
}

// A redact nomination ships the span's own text as one new fact, with
// only the excluded parts replaced; the originals are untouched.
func TestScanRedactsWhenAsked(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	l := newFormLLM(redactNom, hideAcme)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || !res.Nominations[0].Distilled || res.Nominations[0].Title != "Pilot closed" {
		t.Fatalf("want one minted nomination titled by the scan: %+v", res)
	}
	if got := l.called(); len(got) != 1 || got[0] != "redact" {
		t.Errorf("calls = %q, want one redaction and no narration", got)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	minted := getFact(t, dbPath, pending[0].DistilledID)
	want := "# Pilot closed\n\nClosed the pilot with [client] today.\n\nNext step: send the invoice."
	if minted.Content != want {
		t.Errorf("redacted fact = %q, want %q", minted.Content, want)
	}
	if minted.Metadata["distilled_from"] != string(ids[0])+","+string(ids[1]) {
		t.Errorf("redacted fact provenance = %q", minted.Metadata["distilled_from"])
	}
	if len(minted.Metadata) != 1 {
		t.Errorf("redacted fact carries metadata beyond its provenance: %v", minted.Metadata)
	}
	if orig := getFact(t, dbPath, string(ids[0])); orig.Content != clientSpan {
		t.Errorf("original edited: %q", orig.Content)
	}
}

// A redaction that changes more than the parts it replaces is refused,
// and the moment is narrated instead.
func TestScanRedactionThatRewritesFallsBackToNarration(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	l := newFormLLM(redactNom, func(s string) string {
		return strings.Replace(hideAcme(s), "today", "this morning", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 2 || got[0] != "redact" || got[1] != "narrate" {
		t.Errorf("calls = %q, want a redaction then a narration", got)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Title != "Narrated account" {
		t.Fatalf("want the narrated record staged: %+v", pending)
	}
	if c := getFact(t, dbPath, pending[0].DistilledID).Content; strings.Contains(c, "this morning") {
		t.Errorf("the rejected redaction shipped: %q", c)
	}
}

// A redacted auto-share still goes through the share check, which reads
// the redacted text, and the share filters, which catch a credential
// the redaction copied through.
func TestScanRedactedAutoShareIsCheckedAndFiltered(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Deploy key AKIAABCDEFGHIJKLMNOP is set.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")

	l := newFormLLM(redactNom, hideAcme)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || res.AutoShared[0].Title != "Pilot closed" {
		t.Fatalf("want the redaction auto-shared: %+v", res)
	}
	calls := l.called()
	if len(calls) != 2 || !strings.HasPrefix(calls[1], "check:# Pilot closed\n\nClosed the pilot with [client] today.") {
		t.Errorf("the share check didn't read the redacted text: %q", calls)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	space, _ := memDB.Store.AllByProject("team-notes")
	memDB.Close()
	shipped := 0
	for _, f := range space {
		if f.Metadata["kind"] == "share-event" {
			continue
		}
		shipped++
		if strings.Contains(f.Content, "Acme") || strings.Contains(f.Content, "AKIA") {
			t.Errorf("shared fact leaks: %q", f.Content)
		}
		if !strings.Contains(f.Content, "[client]") || !strings.Contains(f.Content, "[REDACTED-AWS-KEY-ID]") {
			t.Errorf("shared fact = %q, want the redaction with the key filtered", f.Content)
		}
	}
	if shipped != 1 {
		t.Errorf("want one shared fact, got %d: %+v", shipped, space)
	}
}

// A redaction the share check flags is redrafted as a narrated record.
func TestScanFlaggedRedactionIsNarrated(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")

	flagged := `{"rule": "wins", "leaks": ["clients"], "confidence": 0.3, "reason": "the invoice step identifies the client"}`
	l := newFormLLM(redactNom, hideAcme, flagged, cleanCheck)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || res.AutoShared[0].Title != "Narrated account" {
		t.Fatalf("want the narrated redraft shared: %+v", res)
	}
	calls := l.called()
	if len(calls) != 4 || calls[0] != "redact" || calls[2] != "narrate" {
		t.Errorf("calls = %q, want redact, check, narrate, check", calls)
	}
}

// A nomination that needs hiding, merged into a raw pending span, makes
// the merged item ship a minted fact rather than the raw union.
func TestScanMergeIntoRawSpanMints(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", "Pilot plan drafted.", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	raw := newFormLLM(`[{"title": "Pilot plan", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`, hideAcme)
	if _, err := Scan(root, dbPath, raw, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	redact := newFormLLM(`[{"title": "Pilot closed", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "redact", "redact": ["the client's name"]}]`, hideAcme)
	res, err := Scan(root, dbPath, redact, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 1 || !res.Updated[0].Distilled || res.Updated[0].Facts != 3 {
		t.Fatalf("want the raw span widened and minted: %+v", res)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	c := getFact(t, dbPath, pending[0].DistilledID).Content
	if c != "# Pilot plan\n\nPilot plan drafted.\n\nClosed the pilot with [client] today.\n\nNext step: send the invoice." {
		t.Errorf("merged redaction = %q", c)
	}
}

// A raw share's check reads the span once, as the draft, told that the
// draft is the facts verbatim.
func TestShareCheckSendsRawSpanOnce(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", "Fixed the flaky importer test.", "Raised the timeout to 20s.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n    mode: share\n    target: team-notes\n")

	l := newCheckLLM(`[{"title": "Flake fixed", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`,
		[]string{cleanCheck}, nil)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 {
		t.Fatalf("want the raw span shared: %+v", res)
	}
	if len(*l.checked) != 1 {
		t.Fatalf("want one check call, got %d", len(*l.checked))
	}
	p := (*l.checked)[0]
	if n := strings.Count(p, "Fixed the flaky importer test."); n != 1 {
		t.Errorf("the span appears %d times in the check prompt, want once", n)
	}
	if !strings.Contains(p, "IS the raw facts, shared verbatim") || strings.Contains(p, "RAW FACTS:") {
		t.Errorf("the check isn't told the draft is the facts verbatim: %q", p)
	}
}

const longSpanNom = `[{"title": "Cause found", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`

func longSpan() (finding, dump string) {
	return strings.Repeat("Agent found the cause in the importer. ", 60), strings.Repeat("DEBUG read row ok\n", 500)
}

// A span over the raw cap is trimmed by a redaction that leaves its
// noise out with [omitted].
func TestScanTrimsSpanOverRawCap(t *testing.T) {
	root, dbPath := scanEnv(t)
	finding, dump := longSpan()
	seedContents(t, dbPath, "proj", finding, dump)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n")

	l := newFormLLM(longSpanNom, func(s string) string {
		return strings.Replace(s, strings.TrimSpace(dump), "[omitted]", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 1 || got[0] != "redact" {
		t.Errorf("calls = %q, want one trimming redaction", got)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].DistilledID == "" {
		t.Fatalf("want a minted nomination: %+v", pending)
	}
	c := getFact(t, dbPath, pending[0].DistilledID).Content
	if c != "# Cause found\n\n"+strings.TrimSpace(finding)+"\n\n[omitted]" || len(c) > maxRawChars {
		t.Errorf("trimmed fact = %d chars: %.120q", len(c), c)
	}
}

// A span over the raw cap that the redaction can't trim is narrated.
func TestScanNarratesSpanOverRawCapWhenTrimFails(t *testing.T) {
	root, dbPath := scanEnv(t)
	finding, dump := longSpan()
	seedContents(t, dbPath, "proj", finding, dump)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n")

	l := newFormLLM(longSpanNom, func(s string) string { return s })
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 2 || got[1] != "narrate" {
		t.Errorf("calls = %q, want a redaction then a narration", got)
	}
}

func TestNormalizeFormHideList(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{`[{"title":"t","fact_indices":[0],"redact":["the client"]}]`, FormRedact},
		{`[{"title":"t","fact_indices":[0],"form":"raw","redact":["the client"]}]`, FormRedact},
		{`[{"title":"t","fact_indices":[0],"form":"narrate","redact":["the client"]}]`, FormNarrate},
		{`[{"title":"t","fact_indices":[0],"distill":true,"redact":["x"]}]`, FormNarrate},
		{`[{"title":"t","fact_indices":[0],"form":"raw","redact":""}]`, FormRaw},
		{`[{"title":"t","fact_indices":[0],"form":"raw","redact":null}]`, FormRaw},
		{`[{"title":"t","fact_indices":[0],"form":"redact","redact":"the client"}]`, FormRedact},
	} {
		noms, err := parseNominations(tc.out)
		if err != nil || len(noms) != 1 || noms[0].Form != tc.want {
			t.Errorf("parseNominations(%s) = %+v, %v; want form %q", tc.out, noms, err, tc.want)
		}
	}
}

// The evaluator sees each aimed target's own never rules, marked with
// the target, so it can choose redact or narrate for them.
func TestEvaluatorSeesTargetNeverRules(t *testing.T) {
	root := t.TempDir()
	writeRules(t, root, `rules:
  - title: wins
    criteria: deals closed
    target: team-notes
never:
  - title: secrets
    criteria: credentials
projects:
  - project: team-notes
    never:
      - title: clients
        criteria: client names
`)
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	rules := cfg.aimedRulesFor("")
	var p string
	l := promptLLM{out: "[]", prompt: &p}
	if _, err := Evaluate(l, testFacts(2), rules, evaluatorNever(cfg, rules), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p, "- secrets: credentials\n") || !strings.Contains(p, "- clients: client names (target: team-notes)") {
		t.Errorf("evaluator prompt lacks the global or the target's never rules:\n%s", p)
	}
}

// A redaction that loses the heading is refused: the scan's own title
// could restore what the redaction hid.
func TestScanRedactionThatDropsTheHeadingNarrates(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	l := newFormLLM(redactNom, func(s string) string {
		return strings.Replace(hideAcme(s), "# Pilot closed", "[redacted]", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 2 || got[1] != "narrate" {
		t.Errorf("calls = %q, want the redaction refused and a narration", got)
	}
}

// A redact nomination that falls inside a raw pending item mints it.
func TestScanContainedRedactMintsRawPending(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", "Pilot plan drafted.", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	raw := newFormLLM(`[{"title": "Pilot plan", "summary": "s", "rule": "wins", "fact_indices": [0, 1, 2], "form": "raw"}]`, hideAcme)
	if _, err := Scan(root, dbPath, raw, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].DistilledID == "" {
		t.Fatalf("the raw item should now ship a minted fact: %+v", pending)
	}
	if c := getFact(t, dbPath, pending[0].DistilledID).Content; strings.Contains(c, "Acme") {
		t.Errorf("minted fact still names the client: %q", c)
	}
}

// A minted pending item widened by a raw nomination is narrated again,
// never re-minted as a near-verbatim redaction.
func TestScanMergeIntoMintedPendingNarrates(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.", "Invoice sent.")
	writeRules(t, root, clientRules)

	if _, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	l := newFormLLM(`[{"title": "Invoice", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "raw"}]`, hideAcme)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 1 || got[0] != "narrate" {
		t.Errorf("calls = %q, want one narration over the union", got)
	}
}
