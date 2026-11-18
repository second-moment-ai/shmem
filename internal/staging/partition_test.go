package staging

import (
	"strings"
	"testing"
	"time"
)

func TestSplitSegments(t *testing.T) {
	segs := splitSegments("First one. Second (with a close.) Third? \"Fourth\" ends.\nA new line.\n\nNext fact.")
	var got []string
	for _, s := range segs {
		got = append(got, s.sep+"|"+s.text)
	}
	want := []string{"|First one.", " |Second (with a close.)", " |Third?", " |\"Fourth\" ends.", "\n|A new line.", "\n\n|Next fact."}
	if strings.Join(got, "•") != strings.Join(want, "•") {
		t.Errorf("segments = %q\nwant %q", got, want)
	}
	// Too many sentences: labeled by line, then by paragraph.
	many := strings.Repeat("A sentence here. ", maxPartitionSegments+1)
	if segs := splitSegments(many + "\n\n" + many); len(segs) != 2 {
		t.Errorf("want paragraphs when sentences and lines are too many, got %d segments", len(segs))
	}
}

func TestCopyFor(t *testing.T) {
	segs := splitSegments("Billing one. Billing two. Shared cause. Eng fix. Thanks all. Secret here.")
	labels := [][]string{{"billing"}, {"billing"}, {"billing", "eng"}, {"eng"}, {}, {"eng", "personal"}}
	sib := map[string]bool{"billing": true, "eng": true}
	never := map[string]bool{"personal": true}

	b := copyFor(segs, labels, "billing", sib, never)
	if b.text != "Billing one. Billing two. Shared cause. "+omittedMark+" Thanks all. "+omittedMark || !b.omitted || b.neverHit {
		t.Errorf("billing copy = %+v", b)
	}
	e := copyFor(segs, labels, "eng", sib, never)
	if e.text != omittedMark+" Shared cause. Eng fix. Thanks all. Secret here." || !e.neverHit {
		t.Errorf("eng copy = %+v", e)
	}
	if e.kept != len("Shared cause.Eng fix.Thanks all.Secret here.") {
		t.Errorf("eng kept = %d", e.kept)
	}
}

const (
	siblingRules = `rules:
  - title: billing
    criteria: plans, invoices, payments
    target: billing-team
  - title: eng
    criteria: servers, databases, deploys
    target: eng-team
never:
  - title: personal
    criteria: anything personal
`
	siblingSpan = "Moved Northwind to the annual plan at $24k/yr; the first invoice goes out Friday. " +
		"Once that payment clears, we provision their dedicated Postgres instance in us-east-2. " +
		"Dana will make the Terraform change. Thanks all!"
	siblingNoms = `[{"title": "Northwind annual plan", "summary": "s", "rule": "billing", "fact_indices": [0], "form": "raw"},
		{"title": "Northwind Postgres", "summary": "s", "rule": "eng", "fact_indices": [0], "form": "raw"}]`
)

// partLLM is formLLM that also answers the partition call, and keeps
// every prompt.
type partLLM struct {
	formLLM
	partition string
	prompts   *[]string
}

func (p partLLM) Generate(prompt string) (string, error) {
	p.mu.Lock()
	*p.prompts = append(*p.prompts, prompt)
	p.mu.Unlock()
	if strings.Contains(prompt, partitionPrompt) {
		p.mu.Lock()
		*p.calls = append(*p.calls, "partition")
		p.mu.Unlock()
		return p.partition, nil
	}
	return p.formLLM.Generate(prompt)
}

func newPartLLM(partition string, redact func(string) string) partLLM {
	return partLLM{formLLM: newFormLLM(siblingNoms, redact), partition: partition, prompts: &[]string{}}
}

func stagedByTarget(t *testing.T, root string) map[string]Item {
	t.Helper()
	ib, _ := Open(root)
	defer ib.Close()
	items, _ := ib.List(StatusStaged)
	out := map[string]Item{}
	for _, it := range items {
		out[it.Target] = it
	}
	return out
}

// Each target of a moment nominated for two gets the parts its rule
// covers; one partition call serves both.
func TestScanSiblingsGetTheirOwnParts(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan)
	writeRules(t, root, siblingRules)

	l := newPartLLM(`{"billing": [1], "eng": ["1-3"]}`, hideAcme)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := l.called(); len(got) != 1 || got[0] != "partition" {
		t.Errorf("calls = %q, want one partition call", got)
	}
	items := stagedByTarget(t, root)
	billing, eng := items["billing-team"], items["eng-team"]
	if billing.DistilledID == "" {
		t.Fatalf("billing should get a minted copy: %+v", items)
	}
	want := "# Northwind annual plan\n\nMoved Northwind to the annual plan at $24k/yr; the first invoice goes out Friday. [omitted] Thanks all!"
	if c := getFact(t, dbPath, billing.DistilledID).Content; c != want {
		t.Errorf("billing copy = %q\nwant %q", c, want)
	}
	// Every sentence belongs to eng: it ships the span itself.
	if eng.DistilledID != "" || len(eng.SourceIDs) != 1 {
		t.Errorf("eng should ship the raw span: %+v", eng)
	}
	p := (*l.prompts)[1]
	for _, want := range []string{"billing: plans, invoices, payments (audience: billing-team)", "personal: anything personal (audiences: billing-team, eng-team)", "[4] Thanks all!"} {
		if !strings.Contains(p, want) {
			t.Errorf("partition prompt lacks %q", want)
		}
	}
}

// A kept segment that breaks a never rule goes through word-level
// redaction for that target; left-out parts stay marked through it.
func TestScanSiblingCopyRedactsNeverContent(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", strings.Replace(siblingSpan, "Dana", "Dana (back from leave)", 1))
	writeRules(t, root, siblingRules)

	l := newPartLLM(`{"billing": [1], "eng": ["2-3"], "personal": [3]}`, func(s string) string {
		return strings.Replace(s, "Dana (back from leave)", "[person]", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	eng := stagedByTarget(t, root)["eng-team"]
	c := getFact(t, dbPath, eng.DistilledID).Content
	want := "# Northwind Postgres\n\n[omitted] Once that payment clears, we provision their dedicated Postgres instance in us-east-2. [person] will make the Terraform change. Thanks all!"
	if c != want {
		t.Errorf("eng copy = %q\nwant %q", c, want)
	}
	if calls := l.called(); len(calls) != 2 || calls[1] != "redact" {
		t.Errorf("calls = %q, want partition then one redaction", calls)
	}
}

// A copy that keeps almost nothing is narrated instead, told to leave
// out what only concerns the other target.
func TestScanSiblingBelowFloorNarrates(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan)
	writeRules(t, root, siblingRules)

	l := newPartLLM(`{"billing": ["1-3"]}`, hideAcme)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	eng := stagedByTarget(t, root)["eng-team"]
	if eng.Title != "Narrated account" {
		t.Fatalf("eng should be narrated: %+v", eng)
	}
	var narration string
	for _, p := range *l.prompts {
		if strings.Contains(p, "STRICT OMISSIONS") {
			narration = p
		}
	}
	if !strings.Contains(narration, `Anything that concerns only "billing" (plans, invoices, payments) and not "eng"`) {
		t.Errorf("narration isn't told to leave out billing's part: %q", narration)
	}
}

// A partition that fails leaves each sibling to its own path.
func TestScanSiblingPartitionFailureFallsBack(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan)
	writeRules(t, root, siblingRules)

	l := newPartLLM(`{"billing": [1], "eng": ["2-5"]}`, hideAcme) // there are 4 segments
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	items := stagedByTarget(t, root)
	if len(items) != 2 || items["billing-team"].DistilledID != "" || items["eng-team"].DistilledID != "" {
		t.Errorf("want both raw after a failed partition: %+v", items)
	}
	if calls := l.called(); len(calls) != 1 {
		t.Errorf("calls = %q, want the one failed partition and nothing else", calls)
	}
}

func TestParseLabels(t *testing.T) {
	known := map[string]bool{"billing": true, "eng": true, "personal": true}
	labels, err := parseLabels(`Here: {"billing": [1, "3-4"], "eng": ["4-5", 4], "personal": ["2"]}`, 6, known)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"billing"}, {"personal"}, {"billing"}, {"billing", "eng"}, {"eng"}, nil}
	for i := range want {
		if strings.Join(labels[i], ",") != strings.Join(want[i], ",") {
			t.Errorf("segment %d = %v, want %v", i+1, labels[i], want[i])
		}
	}
	for _, bad := range []string{
		`{"billing": [0]}`,
		`{"billing": [7]}`,
		`{"billing": ["3-9"]}`,
		`{"billing": ["4-2"]}`,
		`{"billing": ["three"]}`,
		`{"billing": [1.5]}`,
		`{"marketing": [1]}`,
		`{"billing": 1}`,
		`no json`,
	} {
		if _, err := parseLabels(bad, 6, known); err == nil {
			t.Errorf("parseLabels(%s) accepted", bad)
		}
	}
}

// When a target's copy is redacted, the redaction's keep floor is
// measured against the copy, not the whole span: a copy that keeps a
// small share of a long span is legitimate.
func TestScanSiblingRedactionFloorIsAgainstTheCopy(t *testing.T) {
	root, dbPath := scanEnv(t)
	engPart := strings.Repeat("The eng team rebuilt the deploy pipeline step by step. ", 60) // ~3.3k chars
	seedContents(t, dbPath, "proj", "Northwind moves to the annual plan at $24k/yr, said Dana (back from leave). "+engPart)
	writeRules(t, root, siblingRules)

	// Billing's copy is one sentence of a ~3.4k span (under 30%, and
	// under 2,000 chars); its never hit is one name.
	l := newPartLLM(`{"billing": [1], "eng": ["2-61"], "personal": [1]}`, func(s string) string {
		return strings.Replace(s, "Dana (back from leave)", "[person]", 1)
	})
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	billing := stagedByTarget(t, root)["billing-team"]
	if billing.DistilledID == "" || billing.Title == "Narrated account" {
		t.Fatalf("billing's redacted copy should ship, not a narration: %+v", billing)
	}
	want := "# Northwind annual plan\n\nNorthwind moves to the annual plan at $24k/yr, said [person]. [omitted]"
	if c := getFact(t, dbPath, billing.DistilledID).Content; c != want {
		t.Errorf("billing copy = %q\nwant %q", c, want)
	}
}
