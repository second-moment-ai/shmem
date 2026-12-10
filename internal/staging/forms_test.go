package staging

import (
	"errors"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"slices"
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
// scripted verdict (clean once they run out). It records the calls. A
// request for a headline of what ships (see shippedTitle) is answered
// with *title, and its prompt kept in titled, apart from calls; with
// none set the answer is empty, so the item keeps the title it had.
type formLLM struct {
	scriptedLLM
	nomination string
	redact     func(string) string
	narrated   string
	title      *string
	titled     *[]string
	mu         *sync.Mutex
	checks     *[]string
	calls      *[]string // "redact", "narrate", "check:<draft>"
}

func newFormLLM(nomination string, redact func(string) string, checks ...string) formLLM {
	return formLLM{nomination: nomination, redact: redact,
		narrated: "TITLE: Narrated account\n\nUser asked for a fix.\nAgent made it.",
		title:    new(string), titled: &[]string{},
		mu: &sync.Mutex{}, checks: &checks, calls: &[]string{}}
}

func (f formLLM) Generate(prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(prompt, "ACTIVITY LOG"):
		return f.nomination, nil
	case strings.Contains(prompt, distill.TitlePromptLead):
		*f.titled = append(*f.titled, prompt)
		return *f.title, nil
	case strings.Contains(prompt, checkPrompt):
		_, draft, ok := strings.Cut(prompt, "\nDRAFT:\n")
		if !ok { // a span checked as shipped: raw, or redacted fact by fact
			_, draft, _ = strings.Cut(prompt, "shared verbatim):\n")
		}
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
	sources := make([]types.Source, len(contents))
	for i := range sources {
		sources[i] = types.SourceUser
	}
	return seedSourced(t, dbPath, project, sources, contents...)
}

// seedSourced is seedContents with each fact's source given.
func seedSourced(t *testing.T, dbPath, project string, sources []types.Source, contents ...string) []types.FactID {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	var ids []types.FactID
	for i, c := range contents {
		id, err := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: c, Source: sources[i],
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

// shipped is what sharing it would place, fact by fact, as its contents.
func shipped(t *testing.T, dbPath string, it Item) []string {
	t.Helper()
	var out []string
	for _, id := range it.Shipping() {
		out = append(out, getFact(t, dbPath, id).Content)
	}
	return out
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

// A redact nomination ships the span fact by fact: a fact the
// redaction changed as a stand-in with its redacted text, keeping who
// said it and when; the rest as themselves. The originals are untouched.
func TestScanRedactsWhenAsked(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	l := newFormLLM(redactNom, hideAcme)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Distilled || res.Nominations[0].Title != "Pilot closed" {
		t.Fatalf("want one redacted span nomination titled by the scan: %+v", res)
	}
	calls := l.called()
	if got := withoutChecks(calls); len(got) != 1 || got[0] != "redact" {
		t.Errorf("calls = %q, want one redaction and no narration", got)
	}
	// A redacted draft is read by the share check before anyone approves
	// it: a line the redaction restored or missed would show there.
	if len(calls) != 2 || !strings.HasPrefix(calls[1], "check:") || strings.Contains(calls[1], "Acme") {
		t.Errorf("calls = %q, want the redacted draft checked", calls)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	ship := pending[0].ShipIDs
	if pending[0].DistilledID != "" || len(ship) != 2 || ship[0] == string(ids[0]) || ship[1] != string(ids[1]) {
		t.Fatalf("want a stand-in for the first fact and the second as itself: %+v", pending[0])
	}
	orig, stand := getFact(t, dbPath, string(ids[0])), getFact(t, dbPath, ship[0])
	if stand.Content != "Closed the pilot with [client] today." {
		t.Errorf("stand-in = %q", stand.Content)
	}
	if stand.Source != orig.Source || !stand.Timestamp.Equal(orig.Timestamp) || stand.Project != "proj" {
		t.Errorf("stand-in lost its place: source %q at %v in %q, want %q at %v in proj", stand.Source, stand.Timestamp, stand.Project, orig.Source, orig.Timestamp)
	}
	if stand.Metadata["distilled_from"] != string(ids[0]) || stand.Metadata["redacted_by"] != "share-redaction" {
		t.Errorf("stand-in provenance = %v", stand.Metadata)
	}
	if orig.Content != clientSpan {
		t.Errorf("original edited: %q", orig.Content)
	}
}

// A fact the redaction rewrites is asked for once more; still wrong, it
// alone is narrated, in its place, and the fact the redaction got right
// ships as itself.
func TestScanRedactionThatRewritesNarratesOnlyThatFact(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	l := newFormLLM(redactNom, func(s string) string {
		return strings.Replace(hideAcme(s), "today", "this morning", 1)
	})
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := withoutChecks(l.called()); len(got) != 3 || got[0] != "redact" || got[1] != "redact" || got[2] != "narrate" {
		t.Errorf("calls = %q, want a redaction, a retry of the failing fact, then its narration", got)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Narrated != "" {
		t.Errorf("the moment shouldn't count as narrated: %+v", res.Nominations)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormRedact {
		t.Fatalf("want a redacted span staged: %+v", pending)
	}
	ship := pending[0].ShipIDs
	if n := len(ship); n < 2 || ship[n-1] != string(ids[1]) {
		t.Fatalf("want the narrated lines, then the second fact as itself: %v", ship)
	}
	for _, id := range ship[:len(ship)-1] {
		f := getFact(t, dbPath, id)
		if !types.IsNarrated(*f) || strings.Contains(f.Content, "this morning") || strings.Contains(f.Content, "Acme") {
			t.Errorf("first fact's stand-in = %q (narrated %v), want a narrated line without the rewrite or the client", f.Content, types.IsNarrated(*f))
		}
		// A redacted span is the speakers' own words: a record narrated
		// inside it carries no headline.
		if strings.HasPrefix(f.Content, "# ") {
			t.Errorf("a record narrated inside a redacted span leads with a headline: %q", f.Content)
		}
	}
}

// When too little of the span survives a redaction, the whole moment
// is narrated.
func TestScanRedactionThatKeepsTooLittleNarratesTheMoment(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)

	l := newFormLLM(redactNom, func(s string) string { return strings.ReplaceAll(s, "the", "a") })
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || !strings.HasPrefix(res.Nominations[0].Narrated, "the redaction failed: ") {
		t.Errorf("narrated because %+v, want the failed redaction", res.Nominations)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Title != "Narrated account" || !pending[0].Narrated() {
		t.Fatalf("want the narrated record staged: %+v", pending)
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
	if len(calls) != 2 || !strings.Contains(calls[1], "Closed the pilot with [client] today.") || strings.Contains(calls[1], "Acme") {
		t.Errorf("the share check didn't read the redacted text: %q", calls)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	space, _ := memDB.Store.AllByProject("team-notes")
	memDB.Close()
	var shipped []string
	for _, f := range space {
		if f.Metadata["kind"] == "share-event" {
			continue
		}
		shipped = append(shipped, f.Content)
		if strings.Contains(f.Content, "Acme") || strings.Contains(f.Content, "AKIA") {
			t.Errorf("shared fact leaks: %q", f.Content)
		}
	}
	joined := strings.Join(shipped, "\n")
	if len(shipped) != 2 || !strings.Contains(joined, "[client]") || !strings.Contains(joined, "[REDACTED-AWS-KEY-ID]") {
		t.Errorf("want the two facts shared, redacted and with the key filtered: %q", shipped)
	}
}

// standInsIn lists the redaction stand-ins in the store, by id.
func standInsIn(t *testing.T, dbPath string) map[string]string {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, _ := memDB.Store.All()
	out := map[string]string{}
	for _, f := range all {
		if f.Metadata["redacted_by"] == "share-redaction" {
			out[string(f.ID)] = f.Content
		}
	}
	return out
}

// A redaction the share check flags is redacted again, record by
// record, told what the check objected to: a record it leaves alone
// keeps what it shipped, a changed one gets a new stand-in.
func TestScanFlaggedRedactionIsRedactedAgain(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice to Jane Roe.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")

	flagged := `{"rule": "wins", "leaks": ["clients"], "confidence": 0.3, "reason": "Jane Roe is the client's buyer"}`
	first := true
	l := newPartLLM("", func(s string) string {
		if first {
			first = false
			return hideAcme(s)
		}
		return strings.ReplaceAll(s, "Jane Roe", "[person]")
	}, flagged, cleanCheck)
	l.nomination = redactNom
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || res.AutoShared[0].Title != "Pilot closed" {
		t.Fatalf("want the re-redaction shared under its title: %+v", res)
	}
	calls := l.called()
	if len(calls) != 4 || calls[0] != "redact" || calls[2] != "redact" || !strings.Contains(calls[3], "[person]") {
		t.Fatalf("calls = %q, want redact, check, redact, check of the re-redaction", calls)
	}
	var again string
	for _, p := range *l.prompts {
		if strings.Contains(p, redactPrompt) && strings.Contains(p, "[client]") {
			again = p
		}
	}
	if !strings.Contains(again, "A reviewer flagged the previous draft for breaking clients: Jane Roe is the client's buyer") ||
		!strings.Contains(again, "the client's name") {
		t.Errorf("the re-redaction isn't told the nomination's hide list and the check's objection:\n%s", again)
	}
	if strings.Contains(again, "Acme") {
		t.Errorf("the re-redaction should redact what shipped, not the raw span:\n%s", again)
	}
	got := res.AutoShared[0].FactIDs
	stands := standInsIn(t, dbPath)
	if len(got) != 2 || stands[got[0]] != "Closed the pilot with [client] today." || stands[got[1]] != "Next step: send the invoice to [person]." {
		t.Errorf("shared %v (stand-ins %q), want the first stand-in kept and a new one for the second fact", got, stands)
	}
	if len(stands) != 2 || got[1] == string(ids[1]) {
		t.Errorf("stand-ins = %q, want exactly the two that ship", stands)
	}
}

// A re-redaction still flagged, or one that can't be done, falls back
// to a narrated record, and every stand-in is deleted.
func TestScanFlaggedRedactionFallsBackToNarration(t *testing.T) {
	flagged := `{"rule": "wins", "leaks": ["clients"], "confidence": 0.3, "reason": "the invoice step identifies the client"}`
	for _, tc := range []struct {
		name   string
		again  func(string) string
		checks []string
		want   []string
	}{
		{"still flagged", func(s string) string { return strings.Replace(s, "the invoice", "the [redacted]", 1) },
			[]string{flagged, flagged, cleanCheck}, []string{"redact", "check", "redact", "check", "narrate", "check"}},
		{"cannot redact", func(string) string { return "CANNOT REDACT" },
			[]string{flagged, cleanCheck}, []string{"redact", "check", "redact", "narrate", "check"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, dbPath := scanEnv(t)
			seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
			writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")

			first := true
			l := newFormLLM(redactNom, func(s string) string {
				if first {
					first = false
					return hideAcme(s)
				}
				return tc.again(s)
			}, tc.checks...)
			res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
			if err != nil {
				t.Fatal(err)
			}
			if len(res.AutoShared) == 1 && !strings.HasPrefix(res.AutoShared[0].Narrated, narratedByCheck+": clients") {
				t.Errorf("narrated because %q, want %q", res.AutoShared[0].Narrated, narratedByCheck)
			}
			ib0, _ := Open(root)
			shared, _ := ib0.List(StatusAutoShared)
			ib0.Close()
			if len(shared) != 1 || !strings.HasPrefix(shared[0].NarratedWhy, narratedByCheck+": clients") {
				t.Errorf("stored narrated_why %+v, want %q with the check's objection", shared, narratedByCheck)
			}
			if len(res.AutoShared) != 1 || res.AutoShared[0].Title != "Narrated account" {
				t.Fatalf("want the narrated redraft shared: %+v", res)
			}
			calls := l.called()
			kinds := make([]string, len(calls))
			for i, c := range calls {
				kinds[i], _, _ = strings.Cut(c, ":")
			}
			if !slices.Equal(kinds, tc.want) {
				t.Errorf("calls = %q, want %q", kinds, tc.want)
			}
			if stands := standInsIn(t, dbPath); len(stands) != 0 {
				t.Errorf("rejected stand-ins survived: %q", stands)
			}
		})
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
	if len(res.Updated) != 1 || res.Updated[0].Facts != 3 {
		t.Fatalf("want the raw span widened: %+v", res)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending[0].ShipIDs) != 3 {
		t.Fatalf("want the widened span redacted fact by fact: %+v", pending[0])
	}
	var got []string
	for _, id := range pending[0].ShipIDs {
		got = append(got, getFact(t, dbPath, id).Content)
	}
	if strings.Join(got, "|") != "Pilot plan drafted.|Closed the pilot with [client] today.|Next step: send the invoice." {
		t.Errorf("merged redaction = %q", got)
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
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceLLM, types.SourceTool}, finding, dump)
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
	if len(pending) != 1 || len(pending[0].ShipIDs) != 2 {
		t.Fatalf("want a redacted span: %+v", pending)
	}
	first, second := getFact(t, dbPath, pending[0].ShipIDs[0]).Content, getFact(t, dbPath, pending[0].ShipIDs[1]).Content
	if first != finding || second != "[omitted]" {
		t.Errorf("trimmed span = %.80q, %.80q; want the finding as is and the dump omitted", first, second)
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
	if len(pending) != 1 || len(pending[0].Shipping()) != 3 || slices.Equal(pending[0].Shipping(), pending[0].SourceIDs) {
		t.Fatalf("the raw item should now ship a redacted span: %+v", pending)
	}
	for _, id := range pending[0].Shipping() {
		if c := getFact(t, dbPath, id).Content; strings.Contains(c, "Acme") {
			t.Errorf("shipped fact still names the client: %q", c)
		}
	}
}

// A redacted pending item widened by a raw nomination is redacted
// again over the union, with its own hide list: never narrated, and
// never shipped with what it hid.
func TestScanMergeIntoRedactedPendingRedactsTheUnion(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.", "Invoice sent to Acme Corp.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n")

	if _, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	l := newPartLLM("", hideAcme)
	l.nomination = `[{"title": "Invoice", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "raw"}]`
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := withoutChecks(l.called()); len(got) != 1 || got[0] != "redact" {
		t.Errorf("calls = %q, want one redaction over the union", got)
	}
	if p := (*l.prompts)[1]; !strings.Contains(p, "- the client's name\n") {
		t.Errorf("the merge's redaction lacks the item's hide list:\n%s", p)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormRedact || pending[0].Title != "Pilot closed" || len(pending[0].SourceIDs) != 3 {
		t.Fatalf("want one redacted item over the union: %+v", pending)
	}
	if got := strings.Join(shipped(t, dbPath, pending[0]), "|"); got != "Closed the pilot with [client] today.|Next step: send the invoice.|Invoice sent to [client]." {
		t.Errorf("merged redaction = %q", got)
	}
	if !slices.Equal(pending[0].Hide, []string{"the client's name"}) {
		t.Errorf("hide = %q, want the item's own", pending[0].Hide)
	}
	// The first redaction's stand-in is replaced, not left behind.
	if stands := standInsIn(t, dbPath); len(stands) != 2 {
		t.Errorf("stand-ins = %q, want the two the item ships", stands)
	}
}

// A narrated pending item stays narrated when a merge widens it, and a
// redacted one widened by a narrate nomination is narrated: the union
// takes the stricter form, leaving out what either side's hide list
// names.
func TestScanMergeTakesTheStricterForm(t *testing.T) {
	narrateNom := `[{"title": "Pilot closed", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "narrate", "redact": ["the buyer's name"]}]`
	for _, tc := range []struct{ name, first, second string }{
		{"narrated item", narrateNom, `[{"title": "Invoice", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "redact", "redact": ["the client's name"]}]`},
		{"narrate nomination", strings.Replace(redactNom, "the client's name", "the buyer's name", 1), `[{"title": "Invoice", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "narrate", "redact": ["the client's name"]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, dbPath := scanEnv(t)
			seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.", "Invoice sent.")
			writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n")

			if _, err := Scan(root, dbPath, newFormLLM(tc.first, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
				t.Fatal(err)
			}
			l := newPartLLM("", hideAcme)
			l.nomination = tc.second
			if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
				t.Fatal(err)
			}
			if got := l.called(); len(got) != 1 || got[0] != "narrate" {
				t.Errorf("calls = %q, want one narration over the union", got)
			}
			if p := narrationPrompt(l); !strings.Contains(p, "the buyer's name") || !strings.Contains(p, "the client's name") {
				t.Errorf("the narration isn't told both hide lists:\n%s", p)
			}
			ib, _ := Open(root)
			pending, _ := ib.List(StatusStaged)
			ib.Close()
			if len(pending) != 1 || pending[0].Form != FormNarrate || len(pending[0].SourceIDs) != 3 {
				t.Fatalf("want one narrated item over the union: %+v", pending)
			}
		})
	}
}

// A narrated nomination ships one fact per step, each in its record's
// place: the line's speaker, the record's time and session, marked
// narrated, the first carrying the narration's title.
func TestScanNarrationShipsLinesInPlace(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", "Why does the importer drop rows?", "Raised the batch size; no change.")
	writeRules(t, root, clientRules)
	l := newFormLLM(`[{"title": "Importer", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "narrate"}]`, hideAcme)
	l.narrated = "TITLE: Importer rows\n\n[0] User asked why the importer drops rows.\n[1] Agent raised the batch size; no change.\nAgent kept looking."
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Narrated != narratedByEvaluator {
		t.Errorf("narrated because %+v, want %q", res.Nominations, narratedByEvaluator)
	}
	ib0, _ := Open(root)
	stored, _ := ib0.List(StatusStaged)
	ib0.Close()
	if len(stored) != 1 || stored[0].NarratedWhy != narratedByEvaluator {
		t.Errorf("stored narrated_why %+v, want %q", stored, narratedByEvaluator)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormNarrate || len(pending[0].ShipIDs) != 3 {
		t.Fatalf("want a 3-line narration: %+v", pending)
	}
	src := []*types.Fact{getFact(t, dbPath, string(ids[0])), getFact(t, dbPath, string(ids[1]))}
	var prev time.Time
	for i, wantSrc := range []struct {
		speaker types.Source
		record  int
	}{{types.SourceUser, 0}, {types.SourceLLM, 1}, {types.SourceLLM, 1}} {
		f := getFact(t, dbPath, pending[0].ShipIDs[i])
		if f.Source != wantSrc.speaker || !types.IsNarrated(*f) || f.Project != "proj" {
			t.Errorf("line %d: source %q narrated %v project %q", i, f.Source, types.IsNarrated(*f), f.Project)
		}
		if at := f.Timestamp; at.Before(src[wantSrc.record].Timestamp) || at.Sub(src[wantSrc.record].Timestamp) > time.Second || !at.After(prev) {
			t.Errorf("line %d at %v: want its record's time (%v), in order", i, at, src[wantSrc.record].Timestamp)
		}
		prev = f.Timestamp
	}
	if f := getFact(t, dbPath, pending[0].ShipIDs[0]); f.Metadata["narration_title"] != "Importer rows" {
		t.Errorf("first line's title = %q", f.Metadata["narration_title"])
	}
	// The first line leads with the headline, the same one the sharer's
	// own log records (the item's title), so readers in other accounts
	// see it too; the other lines carry none.
	if pending[0].Title != "Importer rows" {
		t.Errorf("item title = %q, want the narration's", pending[0].Title)
	}
	for i, want := range []string{"# Importer rows\nUser asked why the importer drops rows.", "Agent raised the batch size; no change.", "Agent kept looking."} {
		if f := getFact(t, dbPath, pending[0].ShipIDs[i]); f.Content != want {
			t.Errorf("line %d = %q, want %q", i, f.Content, want)
		}
	}
}

// A span trimmed to the raw cap with nothing named to hide keeps a tool
// call's line when the redaction drops the call as noise.
func TestScanRedactionKeepsToolCallLines(t *testing.T) {
	root, dbPath := scanEnv(t)
	finding, dump := longSpan()
	ids := seedSourced(t, dbPath, "proj", []types.Source{types.SourceLLM, types.SourceTool, types.SourceTool},
		finding, dump, "[Bash] grep -c rows import.log\n412")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n")
	// The call goes to the redaction collapsed, and comes back omitted.
	l := newFormLLM(`[{"title": "Cause found", "summary": "s", "rule": "wins", "fact_indices": [0, 1, 2], "form": "raw"}]`, func(s string) string {
		s = strings.Replace(s, strings.TrimSpace(dump), "[omitted]", 1)
		return strings.Replace(s, "[Bash] grep -c rows import.log\n[output omitted]", "[omitted]", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormRedact {
		t.Fatalf("want a redacted span: %+v (calls %q)", pending, l.called())
	}
	// Restored, the call is what was sent, so the fact ships as itself
	// (collapsed at share time), not as an [omitted] stand-in.
	if ship := pending[0].ShipIDs; len(ship) != 3 || ship[2] != string(ids[2]) {
		t.Errorf("ship ids %v, want the tool call shipped as itself (%s)", ship, ids[2])
	}
	p, err := PreviewNomination(root, dbPath, pending[0].ID, "dan", "test")
	if err != nil || len(p.Facts) != 3 || p.Facts[2].Content != "[Bash] grep -c rows import.log\n[output omitted]" {
		t.Errorf("preview = %+v, %v; want the call line with its output omitted", p.Facts, err)
	}
}

// A tool call the redaction drops while hiding something gets its call
// line back, and the share check reads it before the draft is staged:
// a line that holds what must be hidden is flagged, and the moment is
// redrafted without it.
func TestScanRestoredHiddenCallLineIsCaughtByTheCheck(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceUser, types.SourceTool},
		"Pull up the deal terms and summarize what changed since the last draft, especially the closing conditions and timeline.",
		"[Bash] cat ~/deals/falcon-acquisition-terms.md\nPrice: $40M")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals\nnever:\n  - title: falcon\n    criteria: nothing about the Falcon acquisition\n")
	flagged := `{"rule": "wins", "leaks": ["falcon"], "confidence": 0.2, "reason": "the call line names the Falcon terms file"}`
	l := newFormLLM(`[{"title": "Deal terms", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "redact"}]`, func(s string) string {
		return strings.Replace(s, "[Bash] cat ~/deals/falcon-acquisition-terms.md\n[output omitted]", "[omitted]", 1)
	}, flagged, flagged, cleanCheck)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	checks := 0
	for _, c := range l.called() {
		if strings.HasPrefix(c, "check:") {
			checks++
			if checks == 1 && !strings.Contains(c, "falcon-acquisition-terms.md") {
				t.Errorf("the first check didn't read the restored call line: %q", c)
			}
		}
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormNarrate {
		t.Fatalf("want the flagged draft redrafted as a narration: %+v", pending)
	}
	for _, c := range shipped(t, dbPath, pending[0]) {
		if strings.Contains(strings.ToLower(c), "falcon") {
			t.Errorf("shipped %q", c)
		}
	}
}

// Trimming a span to the raw cap may not drop a long report whole: the
// redaction is refused and the moment narrated instead.
func TestScanTrimMayNotDropALongReport(t *testing.T) {
	root, dbPath := scanEnv(t)
	finding, _ := longSpan()
	report := strings.Repeat("The subagent traced the failure to the batch size. ", 120)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceLLM, types.SourceLLM}, finding, report)
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n")
	l := newFormLLM(longSpanNom, func(s string) string {
		return strings.Replace(s, strings.TrimSpace(report), "[omitted]", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 2 || got[0] != "redact" || got[1] != "narrate" {
		t.Errorf("calls = %q, want the trimming redaction refused and a narration", got)
	}
}

func TestGuardRecords(t *testing.T) {
	call := types.Fact{Source: types.SourceTool, Content: "[Bash] make test\nok"}
	agent := types.Fact{Source: types.SourceLLM, Content: strings.Repeat("A long report sentence. ", 100)}
	// A call another target's copy left out stays out.
	got, err := guardRecords([]types.Fact{call}, []string{omittedMark}, []string{"[omitted]"})
	if err != nil || got[0] != "[omitted]" {
		t.Errorf("another target's call = %q, %v; want it left out", got, err)
	}
	// A call the redaction dropped as noise keeps its call line.
	got, err = guardRecords([]types.Fact{call}, []string{"[Bash] make test\n[output omitted]"}, []string{"[omitted]"})
	if err != nil || got[0] != "[Bash] make test\n[output omitted]" {
		t.Errorf("dropped call = %q, %v; want its call line", got, err)
	}
	// One it dropped while hiding something is restored too: the share
	// check reads every redacted span, so a line that holds what must be
	// hidden is caught there (TestScanRestoredCallLineIsChecked).
	falcon := types.Fact{Source: types.SourceTool, Content: "[Bash] cat ~/deals/falcon-acquisition-terms.md\nterms"}
	if got, err := guardRecords([]types.Fact{falcon}, []string{"[Bash] cat ~/deals/falcon-acquisition-terms.md\n[output omitted]"}, []string{"[omitted]"}); err != nil || got[0] != "[Bash] cat ~/deals/falcon-acquisition-terms.md\n[output omitted]" {
		t.Errorf("a call dropped while hiding = %q, %v; want its call line, restored", got, err)
	}
	// A restored call line may not put a trimmed span back over the cap.
	near := types.Fact{Source: types.SourceLLM, Content: strings.Repeat("y", maxRawChars)}
	if _, err := guardRecords([]types.Fact{near, call}, []string{near.Content, "[Bash] make test\n" + strings.Repeat("z", 200)}, []string{near.Content, "[omitted]"}); !errors.Is(err, distill.ErrCannotRedact) {
		t.Errorf("a restored call over the cap: err = %v, want ErrCannotRedact", err)
	}
	// A long call line goes to the redaction clipped, as collapsing
	// leaves it; it is still recognized.
	long := types.Fact{Source: types.SourceTool, Content: "[mcp__x__run] " + strings.Repeat("arg ", 120) + "\n{}"}
	clipped := sharing.CollapseTool(long.Content)
	if got, err := guardRecords([]types.Fact{long}, []string{clipped}, []string{"[omitted]"}); err != nil || got[0] != clipped {
		t.Errorf("dropped long call = %.60q, %v; want its clipped call line", got, err)
	}
	// Under the raw cap, a long report may be dropped (a rule can cover
	// all of it); over it, dropping it whole is refused.
	if _, err := guardRecords([]types.Fact{agent}, []string{agent.Content}, []string{"[omitted]"}); err != nil {
		t.Errorf("under the cap: %v", err)
	}
	big := types.Fact{Source: types.SourceLLM, Content: strings.Repeat("x", maxRawChars+1)}
	if _, err := guardRecords([]types.Fact{agent, big}, []string{agent.Content, big.Content}, []string{"[omitted]", big.Content}); !errors.Is(err, distill.ErrCannotRedact) {
		t.Errorf("over the cap, a dropped report: err = %v, want ErrCannotRedact", err)
	}
}

// A redacted span ships each fact it leaves as it was under its own id,
// so a fact the target already holds is left out of it, as from a raw
// span; otherwise sharing would refuse the whole span. A merge into a
// redacted item does the same.
func TestScanRedactedSpanLeavesOutWhatTheTargetHolds(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.", "Invoice sent.", "Paid in full.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan"}
	if _, err := pub.Share([]string{string(ids[1]), string(ids[2])}, "team-notes"); err != nil {
		t.Fatal(err)
	}

	if _, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || !slices.Equal(pending[0].SourceIDs, []string{string(ids[0])}) {
		t.Fatalf("want the redaction over the fact the target doesn't hold: %+v", pending)
	}
	l := newFormLLM(`[{"title": "Paid", "summary": "s", "rule": "wins", "fact_indices": [0, 2, 3], "form": "raw"}]`, hideAcme)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ = Open(root)
	pending, _ = ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || !slices.Equal(pending[0].SourceIDs, []string{string(ids[0]), string(ids[3])}) {
		t.Fatalf("want the merged redaction over the facts the target doesn't hold: %+v", pending)
	}
	if _, err := pub.Share(pending[0].Shipping(), "team-notes"); err != nil {
		t.Errorf("sharing the redacted span: %v", err)
	}
}

// A nomination that falls inside a minted item mints it again only for
// a stricter form, never for a hide list worded anew.
func TestScanContainedNominationMintsOnlyWhenStricter(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n")
	if _, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}

	reworded := newFormLLM(strings.Replace(redactNom, "the client's name", "who the customer is", 1), hideAcme)
	if _, err := Scan(root, dbPath, reworded, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := reworded.called(); len(got) != 0 {
		t.Errorf("a reworded hide list: calls = %q, want none", got)
	}

	stricter := newFormLLM(strings.Replace(redactNom, `"form": "redact"`, `"form": "narrate"`, 1), hideAcme)
	if _, err := Scan(root, dbPath, stricter, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := stricter.called(); len(got) != 1 || got[0] != "narrate" {
		t.Errorf("a narrate nomination inside a redacted item: calls = %q, want one narration", got)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormNarrate || !slices.Equal(pending[0].Hide, []string{"the client's name"}) {
		t.Fatalf("want the item narrated, keeping its hide list: %+v", pending)
	}
	if stands := standInsIn(t, dbPath); len(stands) != 0 {
		t.Errorf("the redaction's stand-ins survived: %q", stands)
	}
}

// A raw span the share check flags is redacted, record by record, told
// what the check objected to, before falling back to a narration.
func TestScanFlaggedRawSpanIsRedacted(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")
	flagged := `{"rule": "wins", "leaks": ["clients"], "confidence": 0.3, "reason": "names the client"}`
	l := newFormLLM(`[{"title": "Pilot closed", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`, hideAcme, flagged, cleanCheck)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	calls := l.called()
	if len(calls) != 3 || calls[1] != "redact" || !strings.Contains(calls[2], "[client]") {
		t.Fatalf("calls = %q, want check, redact, check of the redaction", calls)
	}
	if len(res.AutoShared) != 1 || res.AutoShared[0].Title != "Pilot closed" {
		t.Fatalf("want the redaction shared: %+v", res)
	}
	got := res.AutoShared[0].FactIDs
	if len(got) != 2 || got[1] != string(ids[1]) || standInsIn(t, dbPath)[got[0]] != "Closed the pilot with [client] today." {
		t.Errorf("shared %v, want a stand-in for the first fact and the second as itself", got)
	}
}

// A moment the evaluator chose to narrate keeps that reason when the
// share check has it redrafted.
func TestScanRedraftKeepsTheEvaluatorsReason(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")
	flagged := `{"rule": "wins", "leaks": ["clients"], "confidence": 0.3, "reason": "names the client"}`
	nom := `[{"title": "Pilot closed", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "narrate"}]`
	l := newFormLLM(nom, hideAcme, flagged, cleanCheck)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	shared, _ := ib.List(StatusAutoShared)
	ib.Close()
	if len(shared) != 1 || shared[0].NarratedWhy != narratedByEvaluator {
		t.Fatalf("stored narrated_why %+v, want the evaluator's reason kept", shared)
	}
}

// A nominated span ships its paths scrubbed: the home directory as ~,
// through a stand-in, while the original keeps them.
func TestScanSharesPathsScrubbed(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", "Fixed the importer in /Users/alice/src/app/importer.go.", "Raised the timeout to 20s.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n    mode: share\n    target: team-notes\n")
	l := newCheckLLM(`[{"title": "Importer fixed", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`, []string{cleanCheck}, nil)
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.AutoShared) != 1 {
		t.Fatalf("want the span shared: %+v %v", res, err)
	}
	if p := (*l.checked)[0]; strings.Contains(p, "/Users/alice") || !strings.Contains(p, "~/src/app/importer.go") {
		t.Errorf("the check should read the scrubbed span: %q", p)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	space, _ := memDB.Store.AllByProject("team-notes")
	memDB.Close()
	found := false
	for _, f := range space {
		if strings.Contains(f.Content, "/Users/alice") {
			t.Errorf("a shared fact keeps the home path: %q", f.Content)
		}
		found = found || strings.Contains(f.Content, "~/src/app/importer.go")
	}
	if !found {
		t.Errorf("no shared fact carries the scrubbed path: %+v", space)
	}
	if orig := getFact(t, dbPath, string(ids[0])); !strings.Contains(orig.Content, "/Users/alice") {
		t.Errorf("the original was edited: %q", orig.Content)
	}
}

// A fact whose redaction fails twice, and that the narration has
// nothing to say for, ships as [omitted]; the rest stays redacted.
func TestScanFailedFactWithNoNarrationShipsOmitted(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	l := newFormLLM(redactNom, func(s string) string {
		return strings.Replace(hideAcme(s), "today", "this morning", 1)
	})
	l.narrated = "TITLE: Nothing to share\n\n"
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || pending[0].Form != FormRedact || len(pending[0].ShipIDs) != 2 || pending[0].ShipIDs[1] != string(ids[1]) {
		t.Fatalf("want [omitted] then the second fact as itself: %+v", pending)
	}
	if c := getFact(t, dbPath, pending[0].ShipIDs[0]).Content; c != "[omitted]" {
		t.Errorf("the failed fact shipped as %q, want [omitted]", c)
	}
}

// withoutChecks is calls without the share check's, for tests that count
// the other calls a scan makes.
func withoutChecks(calls []string) []string {
	var out []string
	for _, c := range calls {
		if !strings.HasPrefix(c, "check:") {
			out = append(out, c)
		}
	}
	return out
}

// A span of bare tool calls isn't nominated; one whose call carries a
// commit message is, with the message kept.
func TestScanSkipsBareToolCallSpans(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceTool, types.SourceTool, types.SourceTool},
		"[Bash] cd ~/src/app && make test\nok  app  1.2s",
		"[Edit] ~/src/app/importer.go\n@@ -1 +1 @@",
		"[Bash] git commit -m \"$(cat <<'EOF'\nImporter: stream rows instead of batching\nEOF\n)\"\n[main abc123] Importer: stream rows")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: fixes\n")
	nom := `[{"title": "Bare", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"},
	          {"title": "Committed", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "raw"}]`
	res, err := Scan(root, dbPath, newFormLLM(nom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Title != "Committed" {
		t.Fatalf("want only the span with a commit message nominated: %+v", res.Nominations)
	}
	p, err := PreviewNomination(root, dbPath, res.Nominations[0].ID, "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if c := p.Facts[len(p.Facts)-1].Content; !strings.Contains(c, "Importer: stream rows instead of batching") || strings.Contains(c, "abc123") {
		t.Errorf("the commit ships as %q, want its message kept and its output left out", c)
	}
}

// A tool call the redaction dropped whole, while something was named to
// hide, ships its call line, and the share check reads it.
func TestScanRestoredCallLineIsChecked(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceUser, types.SourceTool},
		clientSpan, "[Bash] grep -c rows import.log\n412")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")
	l := newFormLLM(redactNom, func(s string) string {
		return strings.Replace(hideAcme(s), "[Bash] grep -c rows import.log\n[output omitted]", "[omitted]", 1)
	})
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.AutoShared) != 1 {
		t.Fatalf("want the redacted span shared: %+v %v", res, err)
	}
	checked := false
	for _, c := range l.called() {
		checked = checked || (strings.HasPrefix(c, "check:") && strings.Contains(c, "[Bash] grep -c rows import.log"))
	}
	if !checked {
		t.Errorf("the share check didn't read the restored call line: %q", l.called())
	}
}

// A call the redaction dropped comes back as its call line alone, not
// with the text it carried: that text may be why it was dropped.
func TestGuardRestoresTheCallLineOnly(t *testing.T) {
	note := types.Fact{Source: types.SourceTool, Content: "[Write] ~/notes/acme-deal.md\nAcme signs at $40M."}
	sent := sharing.CollapseTool(note.Content)
	got, err := guardRecords([]types.Fact{note}, []string{sent}, []string{"[omitted]"})
	if err != nil || got[0] != "[Write] ~/notes/acme-deal.md\n"+sharing.ToolOutputOmitted {
		t.Errorf("restored %q, %v; want the call line and the mark only", got, err)
	}
}

// The evaluator reads a tool call as far as it ships: a long commit
// message it keeps is judged whole.
func TestEvaluatorReadsAuthoredTextWhole(t *testing.T) {
	msg := strings.Repeat("Explain the change in detail. ", 100) + "Lena is on a PIP."
	commit := types.Fact{ID: "c", Source: types.SourceTool, Content: "[Bash] git commit -m \"$(cat <<'EOF'\n" + msg + "\nEOF\n)\"\n[main abc] done"}
	if got := numberedFact(0, commit); !strings.Contains(got, "Lena is on a PIP.") {
		t.Errorf("the evaluator stops short of the commit message's end")
	}
}

// A re-redaction still flagged, where the check points at the record
// that breaks the rule, ships without that record instead of narrating
// the moment, and the record's stand-in is deleted.
func TestScanFlaggedRecordIsLeftOut(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, "rules:\n  - title: wins\n    criteria: deals closed\n    mode: share\n    target: team-notes\nnever:\n  - title: clients\n    criteria: client names\n")
	flagged := `{"rule": "wins", "leaks": ["clients"], "confidence": 0.3, "reason": "the invoice step identifies the client"}`
	pointed := `{"rule": "wins", "leaks": ["clients"], "records": [1], "confidence": 0.3, "reason": "the invoice step identifies the client"}`
	first := true
	l := newFormLLM(redactNom, func(s string) string {
		if first {
			first = false
			return hideAcme(s)
		}
		return strings.Replace(s, "the invoice", "the [redacted]", 1)
	}, flagged, pointed, cleanCheck)
	*l.title = "Pilot closed"
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || res.AutoShared[0].Narrated != "" {
		t.Fatalf("want the span shared redacted, without the flagged record: %+v", res)
	}
	// Its headline is written once for the re-redaction, after the
	// record is left out and from what is left: not from the record the
	// check objected to.
	titled := *l.titled
	if len(titled) != 2 || strings.Contains(titled[1], "Next step") || !strings.Contains(titled[1], "Closed the pilot") {
		t.Errorf("title prompts = %q, want one for the scan's redaction and one for the pared span alone", titled)
	}
	if res.AutoShared[0].Title != "Pilot closed" {
		t.Errorf("title = %q", res.AutoShared[0].Title)
	}
	calls := l.called()
	kinds := make([]string, len(calls))
	for i, c := range calls {
		kinds[i], _, _ = strings.Cut(c, ":")
	}
	if !slices.Equal(kinds, []string{"redact", "check", "redact", "check", "check"}) {
		t.Errorf("calls = %q, want a third check of the span without the flagged record, and no narration", kinds)
	}
	got := res.AutoShared[0].FactIDs
	stands := standInsIn(t, dbPath)
	if len(got) != 1 || stands[got[0]] != "Closed the pilot with [client] today." || len(stands) != 1 {
		t.Errorf("shared %v (stand-ins %q), want only the first record's stand-in", got, stands)
	}
}
