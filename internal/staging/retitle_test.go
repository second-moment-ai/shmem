package staging

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

const (
	rawNom     = `[{"title": "Importer drops rows over 10MB", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`
	winsRules  = "rules:\n  - title: wins\n    criteria: fixes\n"
	grepCall   = "[Bash] grep -c dropped import.log\n412 rows dropped on files over 10MB"
	askedToFix = "Please look at why the importer is slow."
)

func stagedItems(t *testing.T, root string) []Item {
	t.Helper()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Close()
	pending, _ := ib.List(StatusStaged)
	return pending
}

// A raw span that ships a tool call without its output is titled from
// what ships: the scan's title may state what only the output showed.
func TestScanRetitlesRawSpanThatLeavesOutToolOutput(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceUser, types.SourceTool}, askedToFix, grepCall)
	writeRules(t, root, winsRules)
	l := newFormLLM(rawNom, hideAcme)
	*l.title = "TITLE: Looked into the slow importer"
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 {
		t.Fatalf("want one nomination: %+v %v", res, err)
	}
	if got := res.Nominations[0].Title; got != "Looked into the slow importer" {
		t.Errorf("title = %q, want the one written from what ships", got)
	}
	if it := stagedItems(t, root); len(it) != 1 || it[0].Title != "Looked into the slow importer" || it[0].Minted() {
		t.Errorf("stored item = %+v, want the raw span under its new title", it)
	}
	if len(*l.titled) != 1 {
		t.Fatalf("title calls = %d, want one", len(*l.titled))
	}
	p := (*l.titled)[0]
	if strings.Contains(p, "412 rows") || !strings.Contains(p, "[output omitted]") || !strings.Contains(p, askedToFix) {
		t.Errorf("the title is written from text that doesn't ship:\n%s", p)
	}
	if !strings.Contains(p, "CURRENT HEADLINE: Importer drops rows over 10MB") {
		t.Errorf("the title call isn't given the scan's headline to keep:\n%s", p)
	}
}

// A raw span that ships as the evaluator read it keeps the scan's
// title, with no model call for another.
func TestScanKeepsTheTitleOfASpanThatShipsWhole(t *testing.T) {
	root, dbPath := scanEnv(t)
	// A path and a session link are rewritten, not left out.
	seedContents(t, dbPath, "proj", askedToFix, "Fixed it in /Users/alice/src/importer.go.\n\nhttps://claude.ai/code/session_01AbC")
	writeRules(t, root, winsRules)
	l := newFormLLM(rawNom, hideAcme)
	*l.title = "TITLE: Something else"
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 || res.Nominations[0].Title != "Importer drops rows over 10MB" {
		t.Fatalf("want the scan's title kept: %+v %v", res, err)
	}
	if len(*l.titled) != 0 || len(withoutChecks(l.called())) != 0 {
		t.Errorf("a span that ships whole cost model calls: %d title, %q", len(*l.titled), l.called())
	}
}

// A title the model doesn't give leaves the scan's in place: the
// nomination is still staged.
func TestScanKeepsTheTitleWhenNoneIsWritten(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceUser, types.SourceTool}, askedToFix, grepCall)
	writeRules(t, root, winsRules)
	l := newFormLLM(rawNom, hideAcme)
	*l.title = "I can't write one."
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 || res.Nominations[0].Title != "Importer drops rows over 10MB" {
		t.Fatalf("want the nomination staged under the scan's title: %+v %v", res, err)
	}
}

// A redacted span takes the headline the redaction's own answer gives
// for what it left, at no extra model call.
func TestScanRedactedSpanTakesTheRedactionsTitle(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	nom := strings.Replace(redactNom, "Pilot closed", "Acme Corp pilot closed", 1)
	l := newFormLLM(nom, func(s string) string { return "TITLE: Pilot closed, invoice next\n" + hideAcme(s) })
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 {
		t.Fatalf("want one nomination: %+v %v", res, err)
	}
	if got := res.Nominations[0].Title; got != "Pilot closed, invoice next" {
		t.Errorf("title = %q, want the redaction's", got)
	}
	if got := withoutChecks(l.called()); len(got) != 1 || got[0] != "redact" || len(*l.titled) != 0 {
		t.Errorf("calls = %q and %d title calls, want the one redaction", got, len(*l.titled))
	}
	it := stagedItems(t, root)
	if got := strings.Join(shipped(t, dbPath, it[0]), "|"); got != "Closed the pilot with [client] today.|Next step: send the invoice." {
		t.Errorf("the title line leaked into what ships: %q", got)
	}
}

// A redaction whose answer has no headline is titled by a call that
// reads what ships: the redacted text, never the original.
func TestScanRedactedSpanIsTitledFromWhatShips(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	l := newFormLLM(strings.Replace(redactNom, "Pilot closed", "Acme Corp pilot closed", 1), hideAcme)
	*l.title = "TITLE: Pilot closed"
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 || res.Nominations[0].Title != "Pilot closed" {
		t.Fatalf("want the nomination titled from what ships: %+v %v", res, err)
	}
	if len(*l.titled) != 1 {
		t.Fatalf("title calls = %d, want one", len(*l.titled))
	}
	_, text, _ := strings.Cut((*l.titled)[0], "\nTEXT:\n")
	if strings.Contains(text, "Acme") || !strings.Contains(text, "Closed the pilot with [client] today.") {
		t.Errorf("the title is written from the wrong text:\n%s", text)
	}
}

// A merge that widens a raw span names the union for what it ships.
func TestScanMergeRetitlesTheWiderRawSpan(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedSourced(t, dbPath, "proj", []types.Source{types.SourceUser, types.SourceLLM, types.SourceTool},
		askedToFix, "Looking at the import log.", grepCall)
	writeRules(t, root, winsRules)
	first := newFormLLM(`[{"title": "Asked about the importer", "summary": "s", "rule": "wins", "fact_indices": [0, 1], "form": "raw"}]`, hideAcme)
	if res, err := Scan(root, dbPath, first, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil || len(res.Nominations) != 1 || len(*first.titled) != 0 {
		t.Fatalf("want the first span staged under the scan's title: %+v %v", res, err)
	}
	l := newFormLLM(`[{"title": "Importer drops rows over 10MB", "summary": "s", "rule": "wins", "fact_indices": [1, 2], "form": "raw"}]`, hideAcme)
	*l.title = "TITLE: Checked the import log for dropped rows"
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Updated) != 1 {
		t.Fatalf("want the pending item widened: %+v %v", res, err)
	}
	it := stagedItems(t, root)
	if len(it) != 1 || len(it[0].SourceIDs) != 3 || it[0].Title != "Checked the import log for dropped rows" {
		t.Fatalf("merged item = %+v, want the union under a title from what ships", it)
	}
	if res.Updated[0].Title != it[0].Title {
		t.Errorf("the scan reports %q for an item titled %q", res.Updated[0].Title, it[0].Title)
	}
	if p := (*l.titled)[0]; strings.Contains(p, "412 rows") || !strings.Contains(p, "CURRENT HEADLINE: Asked about the importer") {
		t.Errorf("the merge's title call:\n%s", p)
	}
}
