package staging

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/sharing"
)

func TestSplitSegments(t *testing.T) {
	src := "First one. Second (with a close.) Third? \"Fourth\" ends.\nA new line.\n\nNext fact."
	var got []string
	for _, s := range splitSegments(src) {
		mark := ""
		if s.para {
			mark = "¶"
		}
		got = append(got, mark+src[s.start:s.end])
	}
	want := []string{"First one.", "Second (with a close.)", "Third?", "\"Fourth\" ends.", "A new line.", "¶Next fact."}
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
	src := "Billing one. Billing two. Shared cause. Eng fix. Thanks all. Secret here."
	segs := splitSegments(src)
	labels := [][]string{{"billing"}, {"billing"}, {"billing", "eng"}, {"eng"}, {}, {"eng", "personal"}}
	sib := map[string]bool{"billing": true, "eng": true}
	never := map[string]bool{"personal": true}

	b := copyFor(src, []int{0}, segs, labels, "billing", sib, never)
	if !slices.Equal(b.records, []string{"Billing one. Billing two. Shared cause. " + omittedMark + " Thanks all. " + omittedMark}) || !b.omitted || b.neverHit {
		t.Errorf("billing copy = %+v", b)
	}
	e := copyFor(src, []int{0}, segs, labels, "eng", sib, never)
	if !slices.Equal(e.records, []string{omittedMark + " Shared cause. Eng fix. Thanks all. Secret here."}) || !e.neverHit {
		t.Errorf("eng copy = %+v", e)
	}
	if e.kept != len("Shared cause.Eng fix.Thanks all.Secret here.") {
		t.Errorf("eng kept = %d", e.kept)
	}
}

// A copy is cut from the original text: indentation and line breaks
// survive, and a left-out run keeps the line break before it.
func TestCopyForKeepsIndentation(t *testing.T) {
	src := "Fixed the parser:\n\n    def parse(x):\n        return x.strip()\n\nBilling: invoice resent.\n  - nested item"
	segs := splitBy(src, "line")
	labels := [][]string{{"eng"}, {"eng"}, {"eng"}, {"billing"}, {"eng"}}
	c := copyFor(src, []int{0}, segs, labels, "eng", map[string]bool{"billing": true, "eng": true}, nil)
	want := "Fixed the parser:\n\n    def parse(x):\n        return x.strip()\n\n" + omittedMark + "\n  - nested item"
	if len(c.records) != 1 || c.records[0] != want {
		t.Errorf("copy = %q\nwant %q", c.records, want)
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

func newPartLLM(partition string, redact func(string) string, checks ...string) partLLM {
	return partLLM{formLLM: newFormLLM(siblingNoms, redact, checks...), partition: partition, prompts: &[]string{}}
}

func narrationPrompt(l partLLM) string {
	for _, p := range *l.prompts {
		if strings.Contains(p, "STRICT OMISSIONS") && !strings.Contains(p, redactPrompt) {
			return p
		}
	}
	return ""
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
	if got := withoutChecks(l.called()); len(got) != 1 || got[0] != "partition" {
		t.Errorf("calls = %q, want one partition call", got)
	}
	items := stagedByTarget(t, root)
	billing, eng := items["billing-team"], items["eng-team"]
	if billing.Form != FormRedact {
		t.Fatalf("billing should get a redacted copy: %+v", items)
	}
	want := "Moved Northwind to the annual plan at $24k/yr; the first invoice goes out Friday. [omitted] Thanks all!"
	if c := shipped(t, dbPath, billing); len(c) != 1 || c[0] != want {
		t.Errorf("billing copy = %q\nwant %q", c, want)
	}
	// Every sentence belongs to eng: it ships the span itself.
	if eng.Minted() || len(eng.SourceIDs) != 1 {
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
	c := strings.Join(shipped(t, dbPath, eng), "\n\n")
	want := "[omitted] Once that payment clears, we provision their dedicated Postgres instance in us-east-2. [person] will make the Terraform change. Thanks all!"
	if c != want {
		t.Errorf("eng copy = %q\nwant %q", c, want)
	}
	if calls := withoutChecks(l.called()); len(calls) != 2 || calls[1] != "redact" {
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
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range res.Nominations {
		if want := map[string]string{"eng-team": narratedCopyTooThin, "billing-team": ""}[n.Target]; n.Narrated != want {
			t.Errorf("%s narrated because %q, want %q", n.Target, n.Narrated, want)
		}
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
	if len(items) != 2 || items["billing-team"].Minted() || items["eng-team"].Minted() {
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
	if billing.Form != FormRedact {
		t.Fatalf("billing's redacted copy should ship, not a narration: %+v", billing)
	}
	want := "Northwind moves to the annual plan at $24k/yr, said [person]. [omitted]"
	if c := strings.Join(shipped(t, dbPath, billing), "\n\n"); c != want {
		t.Errorf("billing copy = %q\nwant %q", c, want)
	}
}

// The evaluator's narrate stands for a sibling: the copy only adds the
// other target's part to what the narration leaves out.
func TestScanSiblingNarrateStands(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan)
	writeRules(t, root, siblingRules)

	l := newPartLLM(`{"billing": [1], "eng": ["2-3"]}`, hideAcme)
	l.nomination = strings.Replace(siblingNoms, `"rule": "eng", "fact_indices": [0], "form": "raw"`, `"rule": "eng", "fact_indices": [0], "form": "narrate"`, 1)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if eng := stagedByTarget(t, root)["eng-team"]; eng.Title != "Narrated account" {
		t.Fatalf("eng should be narrated as the evaluator said: %+v", eng)
	}
	if p := narrationPrompt(l); !strings.Contains(p, `concerns only "billing"`) {
		t.Errorf("the narration isn't told to leave out billing's part: %q", p)
	}
}

// A sibling's rule is looked up among its own project's rules: another
// project's rule with the same title must not describe it.
func TestRuleOfIsProjectScoped(t *testing.T) {
	root := t.TempDir()
	writeRules(t, root, `projects:
  - project: alpha
    rules:
      - title: benchmarks
        criteria: alpha's benchmarks
  - project: beta
    rules:
      - title: benchmarks
        criteria: beta's benchmarks
`)
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if r := ruleOf(cfg, Nomination{Rule: "benchmarks", Project: "beta"}); r.Criteria != "beta's benchmarks" {
		t.Errorf("ruleOf = %+v, want beta's rule", r)
	}
}

// When the share check flags a sibling's copy, its redraft still leaves
// out the other target's part.
func TestScanSiblingRedraftKeepsTheSplit(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan)
	writeRules(t, root, strings.Replace(siblingRules, "target: billing-team", "target: billing-team\n    mode: share", 1))

	flagged := `{"rule": "billing", "leaks": ["personal"], "confidence": 0.3, "reason": "names a person"}`
	// The copy needs no redaction; the re-redaction after the flag
	// fails, so the copy is narrated.
	l := newPartLLM(`{"billing": [1], "eng": ["2-3"]}`, func(string) string { return "CANNOT REDACT" }, flagged, cleanCheck)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if p := narrationPrompt(l); !strings.Contains(p, `concerns only "eng"`) {
		t.Errorf("the redraft isn't told to leave out eng's part: %q", p)
	}
}

// A target that already holds part of the span gets a copy of the rest:
// sharing refuses a fact the target holds, which a copy would ship
// under its own id.
func TestScanSiblingCopyLeavesOutWhatTheTargetHolds(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", "Northwind moved to the annual plan at $24k/yr.", "We provision their Postgres instance next. The first invoice goes out Friday.")
	writeRules(t, root, siblingRules)
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan"}
	if _, err := pub.Share([]string{string(ids[0])}, "billing-team"); err != nil {
		t.Fatal(err)
	}

	l := newPartLLM(`{"billing": [1, 3], "eng": [2]}`, hideAcme)
	l.nomination = strings.ReplaceAll(siblingNoms, `"fact_indices": [0]`, `"fact_indices": [0, 1]`)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	billing := stagedByTarget(t, root)["billing-team"]
	if billing.Form != FormRedact || !slices.Equal(billing.SourceIDs, []string{string(ids[1])}) {
		t.Fatalf("billing should get a copy of the fact it doesn't hold: %+v", billing)
	}
	if c := shipped(t, dbPath, billing); len(c) != 1 || c[0] != "[omitted] The first invoice goes out Friday." {
		t.Errorf("billing copy = %q", c)
	}
	if _, err := pub.Share(billing.Shipping(), "billing-team"); err != nil {
		t.Errorf("sharing billing's copy: %v", err)
	}
}

// A target's copy splits back into its facts: a run left out never
// crosses into the next fact, and a fact that is all another target's
// is just the mark, keeping its place.
func TestRecordsFor(t *testing.T) {
	parts := []string{"Billing one. Shared.", "Eng only. Eng too.", "Thanks all."}
	src := strings.Join(parts, "\n\n")
	starts := []int{0, len(parts[0]) + 2, len(parts[0]) + len(parts[1]) + 4}
	segs := splitSegments(src)
	labels := [][]string{{"billing"}, nil, {"eng"}, {"eng"}, nil}
	if len(segs) != len(labels) {
		t.Fatalf("test setup: %d segments", len(segs))
	}
	got := copyFor(src, starts, segs, labels, "billing", map[string]bool{"billing": true, "eng": true}, nil).records
	want := []string{"Billing one. Shared.", omittedMark, "Thanks all."}
	if !slices.Equal(got, want) {
		t.Errorf("records = %q, want %q", got, want)
	}
}

// A merge into one target's nomination of a moment nominated for
// several partitions the union among them again: a fact that only
// concerns the other target is left out of this one's copy, instead of
// shipping with the widened span.
func TestScanMergeKeepsTheSiblingSplit(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", siblingSpan, "The second Northwind invoice goes out next month.")
	writeRules(t, root, siblingRules)

	if _, err := Scan(root, dbPath, newPartLLM(`{"billing": [1], "eng": ["1-3"]}`, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	eng := stagedByTarget(t, root)["eng-team"]
	if eng.Minted() || !slices.Equal(eng.Siblings, []Sibling{{Rule: "billing", Target: "billing-team"}}) {
		t.Fatalf("eng should ship its span raw and know billing's rule: %+v", eng)
	}

	l := newPartLLM(`{"billing": [1, 5], "eng": ["1-3"]}`, hideAcme)
	l.nomination = `[{"title": "Northwind Postgres", "summary": "s", "rule": "eng", "fact_indices": [0, 1], "form": "raw"}]`
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := withoutChecks(l.called()); len(got) != 1 || got[0] != "partition" {
		t.Errorf("calls = %q, want the union partitioned once", got)
	}
	if p := (*l.prompts)[1]; !strings.Contains(p, "billing: plans, invoices, payments (audience: billing-team)") || !strings.Contains(p, "[5] The second Northwind invoice") {
		t.Errorf("the partition doesn't cover billing's rule and the union:\n%s", p)
	}
	eng = stagedByTarget(t, root)["eng-team"]
	if eng.Form != FormRedact || len(eng.SourceIDs) != 2 || eng.ShipIDs[0] != string(ids[0]) {
		t.Fatalf("eng should ship its copy of the union, its own fact as itself: %+v", eng)
	}
	if c := shipped(t, dbPath, eng); len(c) != 2 || c[1] != distill.Omitted {
		t.Errorf("eng copy = %q, want billing's fact left out", c)
	}
	if !slices.Equal(eng.Siblings, []Sibling{{Rule: "billing", Target: "billing-team"}}) {
		t.Errorf("siblings = %v, want billing's kept", eng.Siblings)
	}
}

// A merge that brings siblings to an item nominated for one target
// partitions the union among them, and the item keeps them.
func TestScanMergeTakesTheNominationsSiblings(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", "We provision the Northwind Postgres instance next week.", siblingSpan)
	writeRules(t, root, siblingRules)

	first := newPartLLM("", hideAcme)
	first.nomination = `[{"title": "Northwind Postgres", "summary": "s", "rule": "eng", "fact_indices": [0], "form": "raw"}]`
	if _, err := Scan(root, dbPath, first, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	l := newPartLLM(`{"billing": [2], "eng": [1, "3-4"]}`, hideAcme)
	l.nomination = strings.ReplaceAll(siblingNoms, `"fact_indices": [0]`, `"fact_indices": [0, 1]`)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	eng := stagedByTarget(t, root)["eng-team"]
	if !slices.Equal(eng.Siblings, []Sibling{{Rule: "billing", Target: "billing-team"}}) || eng.Form != FormRedact {
		t.Fatalf("eng should take billing as a sibling and ship its copy: %+v", eng)
	}
	if c := shipped(t, dbPath, eng); len(c) != 2 || !strings.HasPrefix(c[1], "[omitted] Once that payment clears") {
		t.Errorf("eng copy = %q, want billing's part of the second fact left out", c)
	}
}

// A nomination that falls inside an item but brings a sibling it didn't
// have partitions the item's span among them.
func TestScanContainedNominationWithNewSiblingSplits(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan)
	writeRules(t, root, siblingRules)
	first := newPartLLM("", hideAcme)
	first.nomination = `[{"title": "Northwind Postgres", "summary": "s", "rule": "eng", "fact_indices": [0], "form": "raw"}]`
	if _, err := Scan(root, dbPath, first, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	l := newPartLLM(`{"billing": [1], "eng": ["2-3"]}`, hideAcme)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	eng := stagedByTarget(t, root)["eng-team"]
	if eng.Form != FormRedact || len(eng.Siblings) != 1 {
		t.Fatalf("eng should take billing as a sibling and ship its copy: %+v", eng)
	}
	if c := shipped(t, dbPath, eng); len(c) != 1 || !strings.HasPrefix(c[0], "[omitted] Once that payment clears") {
		t.Errorf("eng copy = %q", c)
	}
	if got := withoutChecks(l.called()); len(got) != 1 || got[0] != "partition" {
		t.Errorf("calls = %q, want one partition shared by the merge and billing's fresh copy", got)
	}
}

// Two sibling items widened in one scan share one partition of the
// union.
func TestScanSiblingMergesSharePartition(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", siblingSpan, "The second Northwind invoice goes out next month. Their replica moves to us-west-2.")
	writeRules(t, root, siblingRules)
	if _, err := Scan(root, dbPath, newPartLLM(`{"billing": [1], "eng": ["2-3"]}`, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	l := newPartLLM(`{"billing": [1, 5], "eng": ["2-3", 6]}`, hideAcme)
	l.nomination = strings.ReplaceAll(siblingNoms, `"fact_indices": [0]`, `"fact_indices": [0, 1]`)
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if got := withoutChecks(l.called()); len(got) != 1 || got[0] != "partition" {
		t.Errorf("calls = %q, want both merges to share one partition", got)
	}
	items := stagedByTarget(t, root)
	if len(items["billing-team"].SourceIDs) != 2 || len(items["eng-team"].SourceIDs) != 2 {
		t.Errorf("want both items widened: %+v", items)
	}
}
