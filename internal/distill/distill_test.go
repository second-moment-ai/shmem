package distill

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// fakeLLM answers each Generate with the next of outs (the last one
// repeats) and records the prompts.
type fakeLLM struct {
	outs    []string
	prompts *[]string
}

func newFake(outs ...string) fakeLLM { return fakeLLM{outs: outs, prompts: &[]string{}} }

func (f fakeLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (f fakeLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (f fakeLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (f fakeLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (f fakeLLM) CanGenerate() bool                              { return true }
func (f fakeLLM) Generate(prompt string) (string, error) {
	*f.prompts = append(*f.prompts, prompt)
	return f.outs[min(len(*f.prompts), len(f.outs))-1], nil
}

func sessionFacts() []types.Fact {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return []types.Fact{
		{ID: "a", Source: types.SourceUser, Timestamp: t0, Content: "Why does the importer drop rows?"},
		{ID: "b", Source: types.SourceLLM, Timestamp: t0.Add(time.Minute), Content: "Tried raising the batch size; no change."},
		{ID: "c", Source: types.SourceUser, Timestamp: t0.Add(2 * time.Minute), Content: "Let's switch to streaming."},
	}
}

func TestDistillAsksForReportedTurns(t *testing.T) {
	l := newFake("TITLE: Importer switched to streaming\n\nUser asked why the importer drops rows.\nAgent tried a larger batch size; no change.\nUser decided to switch to streaming.")
	title, body, err := Distill(l, sessionFacts(), "the importer", []string{"customer names"})
	if err != nil {
		t.Fatal(err)
	}
	if title != "Importer switched to streaming" || !strings.HasPrefix(body, "User asked") {
		t.Errorf("title=%q body=%q", title, body)
	}
	p := (*l.prompts)[0]
	for _, want := range []string{
		"reported speech", "one line per step", `labeled "User"`, `labeled "Agent"`,
		"A User line always starts a new turn", "An Agent turn may take several lines",
		"only as the action in a step", "routine reads", "Never put quotation marks", "code identifiers",
		"(user)", "(llm)", "Focus only on material related to: the importer",
		"STRICT OMISSIONS", "- customer names", "TITLE:",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, gone := range []string{"## Outcome", "## Decisions", "## Dead-ends", "## Follow-ups", "same label"} {
		if strings.Contains(p, gone) {
			t.Errorf("prompt still asks for the %q section", gone)
		}
	}
}

func TestSplitTitle(t *testing.T) {
	for _, tc := range []struct{ out, title, body string }{
		{"TITLE: A thing\n\nBody text.", "A thing", "Body text."},
		{"  TITLE: A thing  \nBody text.", "A thing", "Body text."},
		{"TITLE:\nBody only.", "Untitled note", "Body only."},
		{"TITLE:\n# Heading\n\nBody.", "Heading", "# Heading\n\nBody."},
		// A restyled label is still the title line.
		{"Title: A thing\n\nBody text.", "A thing", "Body text."},
		{"title : A thing\nBody text.", "A thing", "Body text."},
		{"**TITLE:** A thing\n\nBody text.", "A thing", "Body text."},
		{"**Title**: A thing\n\nBody text.", "A thing", "Body text."},
		{"**TITLE: A thing**\n\nBody text.", "A thing", "Body text."},
		{"# TITLE: A thing\n\nBody text.", "A thing", "Body text."},
		// Emphasis that belongs to the title stays.
		{"TITLE: _test.go files are skipped\nBody text.", "_test.go files are skipped", "Body text."},
		{"TITLE: globbing *.go and *\nBody text.", "globbing *.go and *", "Body text."},
		// A title can carry angle brackets of its own.
		{"TITLE: <Suspense> fallback flickers inside <Router>\nBody text.", "<Suspense> fallback flickers inside <Router>", "Body text."},
		// A reasoning block before the draft, or a fence around it.
		{"<think>\nThey want a record.\nTITLE: not this\n</think>\n\nTITLE: A thing\n\nBody text.", "A thing", "Body text."},
		{"```\nTITLE: A thing\n\nBody text.\n```", "A thing", "Body text."},
		{"```text\nTITLE: A thing\n\nBody text.\n```", "A thing", "Body text."},
	} {
		title, body, err := splitTitle(tc.out)
		if err != nil || title != tc.title || body != tc.body {
			t.Errorf("splitTitle(%q) = %q, %q, %v; want %q, %q", tc.out, title, body, err, tc.title, tc.body)
		}
	}
}

// A refusal, a question, or the template handed back is not a draft.
func TestSplitTitleRejectsNonDrafts(t *testing.T) {
	for name, out := range map[string]string{
		"clarifying question": "I need more context before I can summarize this. The facts reference a design doc\n" +
			"that isn't included. Could you paste it, or should I summarize only the two replies?",
		"heading without a title line":  "# Heading\n\nBody.",
		"prose":                         "Just prose.",
		"empty":                         "",
		"placeholder word":              "TITLE: TITLE\n\nUser asked.",
		"placeholder word, heading":     "# TITLE\n\nUser asked.",
		"placeholder from the template": "TITLE: <specific title, under 10 words>\n\n<the steps, one per line>",
		"placeholder, restyled":         "**Title:** <Specific title, under 10 words>\n\nUser asked.",
		"reasoning and no draft":        "<think>\nThey want a record.\n</think>\n\nI can't tell which session you mean.",
		"reasoning never closed":        "<think>\nTITLE: A thing\n\nUser asked.",
		"fenced prose":                  "```\nJust prose.\n```",
		"a word ending in title":        "Subtitle: A thing\n\nUser asked.",
	} {
		if title, body, err := splitTitle(out); !errors.Is(err, ErrNotADraft) {
			t.Errorf("%s: splitTitle = %q, %q, %v; want ErrNotADraft", name, title, body, err)
		}
	}
}

// Both entry points reject a reply that is not a draft.
func TestDistillRejectsNonDrafts(t *testing.T) {
	for name, out := range map[string]string{
		"clarifying question": "I need more context before I can summarize this. Could you paste the design doc?",
		"placeholder title":   "TITLE: TITLE\n\n[0] User asked why the importer drops rows.",
	} {
		if title, lines, err := DistillLines(newFake(out), sessionFacts(), "", nil); !errors.Is(err, ErrNotADraft) || title != "" || lines != nil {
			t.Errorf("%s: DistillLines = %q, %+v, %v; want ErrNotADraft and nothing else", name, title, lines, err)
		}
		if title, body, err := Distill(newFake(out), sessionFacts(), "", nil); !errors.Is(err, ErrNotADraft) || title != "" || body != "" {
			t.Errorf("%s: Distill = %q, %q, %v; want ErrNotADraft and nothing else", name, title, body, err)
		}
	}
}

func TestVerifyRedaction(t *testing.T) {
	orig := "# Pricing call\n\nAcme Corp agreed to pay $40,000 for the pilot.\nJane Roe signs on Friday."
	for _, tc := range []struct {
		name, redacted string
		ok             bool
	}{
		{"names and amount", "# Pricing call\n\n[client] agreed to pay [amount] for the pilot.\n[person] signs on Friday.", true},
		{"reflowed whitespace", "# Pricing call\n[client] agreed to pay [amount]\nfor the pilot. [person] signs on Friday.", true},
		{"placeholder at the end", strings.Replace(orig, "Friday.", "[date]", 1), true},
		{"placeholder at the start", strings.Replace(orig, "# Pricing call", "[redacted]", 1), true},
		{"reworded", "# Pricing call\n\n[client] will pay [amount] for the pilot.\n[person] signs on Friday.", false},
		{"text added", "# Pricing call\n\n[client] agreed to pay [amount] for the pilot.\n[person] signs on Friday. Great news!", false},
		{"text dropped", "# Pricing call\n\n[client] agreed to pay [amount] for the pilot.", false},
		{"nothing replaced", orig, false},
		{"placeholder outside the set", strings.Replace(orig, "Acme Corp", "[acme-corp]", 1), false},
		{"placeholder hides no text", strings.Replace(orig, "Acme Corp", "Acme Corp [client]", 1), false},
		{"hides a whole sentence", "# Pricing call\n\n[redacted]\nJane Roe signs on Friday.", false},
	} {
		err := verifyRedaction(orig, tc.redacted)
		if (err == nil) != tc.ok {
			t.Errorf("%s: verifyRedaction = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrCannotRedact) {
			t.Errorf("%s: error %v is not ErrCannotRedact", tc.name, err)
		}
	}
}

func TestRedact(t *testing.T) {
	text := "Acme Corp agreed to pay $40,000 for the pilot."
	want := "[client] agreed to pay [amount] for the pilot."

	l := newFake("```\n" + want + "\n```")
	got, err := Redact(l, text, []string{"client names", "deal amounts"}, 0)
	if err != nil || got != want {
		t.Fatalf("Redact = %q, %v; want %q", got, err, want)
	}
	p := (*l.prompts)[0]
	if !strings.Contains(p, "- client names") || !strings.Contains(p, "[client]") || !strings.Contains(p, "[omitted]") ||
		!strings.Contains(p, text) || strings.Contains(p, "must be under") {
		t.Errorf("redaction prompt lacks what to hide, the placeholders, or the text: %q", p)
	}

	for name, l := range map[string]fakeLLM{
		"declined":  newFake("CANNOT REDACT"),
		"rewritten": newFake("A client agreed to a pilot."),
	} {
		if _, err := Redact(l, text, []string{"client names"}, 0); !errors.Is(err, ErrCannotRedact) {
			t.Errorf("%s: err = %v, want ErrCannotRedact", name, err)
		}
	}

	// Nothing named to hide, or too much text to copy back: no call.
	for _, tc := range []struct {
		text string
		hide []string
	}{
		{text, nil},
		{strings.Repeat("x", maxRedactChars+1), []string{"client names"}},
		{text, nil}, // under the cap: nothing to trim either
	} {
		l := newFake(want)
		if _, err := Redact(l, tc.text, tc.hide, 0); !errors.Is(err, ErrCannotRedact) || len(*l.prompts) != 0 {
			t.Errorf("err = %v after %d calls; want ErrCannotRedact without a call", err, len(*l.prompts))
		}
	}
}

func TestVerifyRedactionOmitted(t *testing.T) {
	orig := "User asked why the build fails on Windows.\n\n" +
		"Agent found the path separator is hard-coded in build.go. " +
		"A fix would be to use filepath.Join everywhere. Want me to add it?\n\n" +
		"$ go test ./...\nok   pkg/a 0.1s\nok   pkg/b 0.2s\nFAIL pkg/c 0.3s"
	for _, tc := range []struct {
		name, redacted string
		ok             bool
	}{
		{"drops sentences", "User asked why the build fails on Windows.\n\nAgent found the path separator is hard-coded in build.go. [omitted]\n\n$ go test ./...\nok   pkg/a 0.1s\nok   pkg/b 0.2s\nFAIL pkg/c 0.3s", true},
		{"drops lines of output", "User asked why the build fails on Windows.\n\nAgent found the path separator is hard-coded in build.go. A fix would be to use filepath.Join everywhere. Want me to add it?\n\n$ go test ./...\n[omitted]\nFAIL pkg/c 0.3s", true},
		{"drops to the end", "User asked why the build fails on Windows.\n\nAgent found the path separator is hard-coded in build.go. [omitted]", true},
		{"with a word placeholder", "User asked why the build fails on Windows.\n\nAgent found the path separator is hard-coded in [project]. [omitted]\n\n$ go test ./...\nok   pkg/a 0.1s\nok   pkg/b 0.2s\nFAIL pkg/c 0.3s", true},
		{"cuts a sentence in half", "User asked why the build fails on Windows.\n\nAgent found the path separator [omitted] A fix would be to use filepath.Join everywhere. Want me to add it?\n\n$ go test ./...\nok   pkg/a 0.1s\nok   pkg/b 0.2s\nFAIL pkg/c 0.3s", false},
		{"starts mid-sentence", "User asked why the build fails on Windows.\n\nAgent found the path [omitted]\n\n$ go test ./...\nok   pkg/a 0.1s\nok   pkg/b 0.2s\nFAIL pkg/c 0.3s", false},
		{"keeps too little", "[omitted] Want me to add it?", false},
		{"rewords around it", "User asked why the build fails on Windows.\n\nAgent found the separator is hard-coded in build.go. [omitted]", false},
	} {
		err := verifyRedaction(orig, tc.redacted)
		if (err == nil) != tc.ok {
			t.Errorf("%s: verifyRedaction = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// A long text is trimmed under the cap with [omitted]; a trim that
// stays over it is refused.
func TestRedactTrimsToCap(t *testing.T) {
	keep := "Agent found the flaky test waits on a 5s timeout. Raised it to 20s in agentcli.go."
	text := keep + "\n\n" + strings.Repeat("log line\n", 20)
	l := newFake(keep + "\n\n[omitted]")
	got, err := Redact(l, text, nil, 200)
	if err != nil || got != keep+"\n\n[omitted]" {
		t.Fatalf("Redact = %q, %v", got, err)
	}
	if p := (*l.prompts)[0]; !strings.Contains(p, "must be under 200") {
		t.Errorf("trim prompt lacks the cap: %q", p)
	}
	if _, err := Redact(newFake(keep+"\n\n[omitted]"), text, nil, 50); !errors.Is(err, ErrCannotRedact) {
		t.Errorf("over-cap trim: err = %v, want ErrCannotRedact", err)
	}
}

// A sentence can end inside closing quotes or brackets.
func TestVerifyRedactionOmittedAfterClosers(t *testing.T) {
	for _, tc := range []struct{ orig, redacted string }{
		{"It failed (on Windows only.) A fix is easy. It passes now.", "It failed (on Windows only.) [omitted] It passes now."},
		{`User said "ship it." Want me to tag it? It shipped.`, `User said "ship it." [omitted] It shipped.`},
		{`Agent asked "merge now?" Merging needs a review. It merged.`, `Agent asked "merge now?" [omitted] It merged.`},
		{"Done (finally!) A fix is easy. Next.", "Done (finally!) [omitted] Next."},
		{"Done. A fix is easy (see #12.) It passes now.", "Done. [omitted] It passes now."},
		{"Done. Ask \u201cwhy?\u201d Then go. It passes now.", "Done. [omitted] It passes now."},
	} {
		if err := verifyRedaction(tc.orig, tc.redacted); err != nil {
			t.Errorf("verifyRedaction(%q, %q) = %v, want ok", tc.orig, tc.redacted, err)
		}
	}
	// A closing bracket alone doesn't end a sentence.
	if err := verifyRedaction("It failed (on Windows) A fix is easy. It passes now.", "It failed (on Windows) [omitted] It passes now."); err == nil {
		t.Error("a bracket with no sentence punctuation counted as a boundary")
	}
}

func TestRedactRecords(t *testing.T) {
	records := []string{
		"Can you check the Acme Corp contract?",
		"The contract with Acme Corp is $40,000 a year. Want me to draft a reply?",
		"[Bash] grep -n total contract.txt\n[output omitted]",
	}
	answer := "<<record 1>>\nCan you check the [client] contract?\n\n" +
		"<<record 2>>\nThe contract with [client] is [amount] a year. [omitted]\n\n" +
		"<<record 3>>\n[Bash] grep -n total contract.txt\n[output omitted]"
	l := newFake(answer)
	got, failed, _, err := RedactRecords(l, records, []string{"client names", "amounts"}, 0)
	if err != nil || failed[0] != nil || failed[1] != nil || failed[2] != nil {
		t.Fatal(err, failed)
	}
	want := []string{
		"Can you check the [client] contract?",
		"The contract with [client] is [amount] a year. [omitted]",
		records[2],
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("record %d = %q, want %q", i+1, got[i], want[i])
		}
	}
	if p := (*l.prompts)[0]; !strings.Contains(p, "<<record 2>>\nThe contract") || !strings.Contains(p, "Copy every one of them exactly") ||
		!strings.Contains(p, "first line of each tool call") {
		t.Errorf("prompt lacks the marked records or the marker rule: %q", p)
	}

	// A record left with nothing becomes [omitted], and keeps its place.
	l = newFake("<<record 1>>\nCan you check the [client] contract?\n\n<<record 2>>\n[omitted]\n\n" +
		"<<record 3>>\n[Bash] grep -n total contract.txt\n[output omitted]")
	if got, _, _, err := RedactRecords(l, records, []string{"client names", "the contract's terms"}, 0); err != nil || got[1] != Omitted {
		t.Errorf("an emptied record = %q, %v; want %q", got, err, Omitted)
	}

	// A swallowed marker garbles the whole answer.
	swallowed := "<<record 1>>\nCan you check the [client] contract?\n\n[omitted]\n\n" +
		"<<record 3>>\n[Bash] grep -n total contract.txt\n[output omitted]"
	if _, _, _, err := RedactRecords(newFake(swallowed), records, []string{"client names"}, 0); !errors.Is(err, ErrCannotRedact) {
		t.Errorf("marker swallowed: err = %v, want ErrCannotRedact", err)
	}
}

// A record the model rewrote fails on its own: it is asked for once
// more, told why, and the others are kept either way.
func TestRedactRecordsRetriesOnlyTheFailingRecord(t *testing.T) {
	records := []string{
		"Can you check the Acme Corp contract?",
		"The contract with Acme Corp renews every year in March, and the notice period is ninety days.",
		"[Bash] grep -n total contract.txt\n[output omitted]",
	}
	first := "<<record 1>>\nPlease check a contract.\n\n" +
		"<<record 2>>\nThe contract with [client] renews every year in March, and the notice period is ninety days.\n\n" +
		"<<record 3>>\n[Bash] grep -n total contract.txt\n[output omitted]"

	l := newFake(first, "<<record 1>>\nCan you check the [client] contract?")
	got, failed, _, err := RedactRecords(l, records, []string{"client names"}, 0)
	if err != nil || failed[0] != nil || got[0] != "Can you check the [client] contract?" || !strings.HasPrefix(got[1], "The contract with [client]") {
		t.Fatalf("retry should fix record 1 and keep the others: %q %v %v", got, failed, err)
	}
	if p := (*l.prompts)[1]; !strings.Contains(p, "record 1: cannot redact") || strings.Contains(p, "<<record 2>>") {
		t.Errorf("the retry should carry record 1 alone, with its error: %q", p)
	}

	// Still wrong on the retry: record 1 comes back failed, the others kept.
	got, failed, _, err = RedactRecords(newFake(first, "<<record 1>>\nPlease check it."), records, []string{"client names"}, 0)
	if err != nil || failed[0] == nil || got[0] != "" || failed[1] != nil || got[2] != records[2] {
		t.Errorf("want record 1 failed and the rest kept: %q %v %v", got, failed, err)
	}
}

// Markdown closers end a sentence, and an omission next to an earlier
// mark is one run.
func TestRedactVerifierBoundaries(t *testing.T) {
	text := "The cause was **a split-brain.** We fixed it in the leader election."
	if err := verifyRedaction(text, "The cause was **a split-brain.** [omitted]"); err != nil {
		t.Errorf("a cut after a bold sentence: %v", err)
	}
	marked := "Billing moved to annual. " + CopyMark + " The worker bills on the anniversary. Thanks all."
	if err := verifyRedaction(marked, "Billing moved to annual. [omitted] [omitted] Thanks all."); err != nil {
		t.Errorf("marks side by side over a copy's mark: %v", err)
	}
}

// Each narrated line cites the record it reports; a missing or
// out-of-range citation takes the line before's, and the label sets
// the speaker.
func TestDistillLines(t *testing.T) {
	facts := sessionFacts()
	l := newFake("TITLE: Importer switched to streaming\n\n" +
		"[0] User asked why the importer drops rows.\n" +
		"[1] Agent tried raising the batch size; no change.\n" +
		"Agent checked the logs too.\n" +
		"[9] User decided to switch to streaming.")
	title, lines, err := DistillLines(l, facts, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []Line{
		{0, types.SourceUser, "User asked why the importer drops rows."},
		{1, types.SourceLLM, "Agent tried raising the batch size; no change."},
		{1, types.SourceLLM, "Agent checked the logs too."},
		{1, types.SourceUser, "User decided to switch to streaming."},
	}
	if title != "Importer switched to streaming" || len(lines) != len(want) {
		t.Fatalf("title %q, %d lines: %+v", title, len(lines), lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("line %d = %+v, want %+v", i, lines[i], want[i])
		}
	}
	if p := (*l.prompts)[0]; !strings.Contains(p, "[2] [") || !strings.Contains(p, "number of the record it reports") {
		t.Errorf("prompt lacks numbered records or the citation rule: %q", p)
	}

	// Distill renders the same lines as one text, without citations.
	_, body, err := Distill(newFake("TITLE: T\n\n[0] User asked.\n[1] Agent answered."), facts, "", nil)
	if err != nil || body != "User asked.\nAgent answered." {
		t.Errorf("Distill body = %q, %v", body, err)
	}
}

// A redaction that rewords text says where, for the reason recorded
// with the narration it falls back to.
func TestRedactSaysWhereItChanged(t *testing.T) {
	_, err := Redact(newFake("[client] agreed to pay [amount] for the trial."), "Acme Corp agreed to pay $40,000 for the pilot.", []string{"client names"}, 0)
	if !errors.Is(err, ErrCannotRedact) || !strings.Contains(err.Error(), `"agreed to pay"`) && !strings.Contains(err.Error(), `"for the trial."`) {
		t.Errorf("err = %v, want it to quote the reworded piece", err)
	}
}

// The word placeholders' share is measured over the span: a short
// message naming two people and a company redacts cleanly.
func TestRedactRecordsWordLimitsAreTheSpans(t *testing.T) {
	records := []string{
		"Loop in Jennifer Martinez and Robert Chen from Globex Corporation.",
		"The migration plan is ready: copy in batches of 5,000, then delete the old rows in the background, and watch the write latency while it runs.",
	}
	answer := "<<record 1>>\nLoop in [person] and [person] from [company].\n\n<<record 2>>\n" + records[1]
	got, failed, _, err := RedactRecords(newFake(answer), records, []string{"names of people and companies"}, 0)
	if err != nil || failed[0] != nil || got[0] != "Loop in [person] and [person] from [company]." {
		t.Errorf("got %q, %v, %v; want the short message redacted", got, failed, err)
	}
}

// A trim with nothing named to hide still gets its retry.
func TestRedactRecordsRetriesATrim(t *testing.T) {
	long := strings.Repeat("The batch job finished and the counts match. ", 30)
	records := []string{"Please check the batch job.", long}
	first := "<<record 1>>\nPlease check a job.\n\n<<record 2>>\n[omitted]"
	l := newFake(first, "<<record 1>>\nPlease check the batch job.")
	got, failed, _, err := RedactRecords(l, records, nil, 400)
	if len(*l.prompts) != 2 {
		t.Fatalf("want a retry, got %d prompts (%v %v)", len(*l.prompts), failed, err)
	}
	if err == nil && failed[0] == nil && got[0] != records[0] {
		t.Errorf("the retried record = %q", got[0])
	}
}

func TestTitle(t *testing.T) {
	const text = "(user) Please look at the importer.\n(tool) [Bash] make test\n[output omitted]"
	for _, tc := range []struct{ answer, want string }{
		{"TITLE: Looked at the importer", "Looked at the importer"},
		{"Here you go:\n\n**Title:** \"Looked at the importer\"\n", "Looked at the importer"},
		{"Looked at the importer", ""},                // no TITLE line
		{"TITLE: " + titlePlaceholder, ""},            // the placeholder copied back
		{"TITLE: " + strings.Repeat("long ", 60), ""}, // not a headline
		{"TITLE:", ""},
	} {
		l := newFake(tc.answer)
		got, err := Title(l, text, "Importer drops rows")
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("Title with answer %q = %q, %v; want %q", tc.answer, got, err, tc.want)
		}
	}
	l := newFake("TITLE: x")
	if _, err := Title(l, text, "Importer drops rows"); err != nil {
		t.Fatal(err)
	}
	if p := (*l.prompts)[0]; !strings.Contains(p, "CURRENT HEADLINE: Importer drops rows") || !strings.Contains(p, text) {
		t.Errorf("prompt lacks the headline to keep or the text:\n%s", p)
	}
	l = newFake("TITLE: x")
	_, _ = Title(l, text, "")
	if strings.Contains((*l.prompts)[0], "CURRENT HEADLINE") {
		t.Errorf("no headline to keep, but the prompt names one:\n%s", (*l.prompts)[0])
	}
	if _, err := Title(newFake("TITLE: x"), "  ", ""); err == nil {
		t.Error("nothing to title must be an error")
	}
}

// A redaction's answer may open with a headline for what it left; it is
// returned apart from the records, and a retry's is not taken.
func TestRedactRecordsReturnsTheTitle(t *testing.T) {
	records := []string{"Closed the pilot with Acme Corp today.", "Next step: send the invoice."}
	l := newFake("TITLE: Pilot closed\n<<record 1>>\nClosed the pilot with [client] today.\n<<record 2>>\nNext step: send the invoice.")
	got, failed, title, err := RedactRecords(l, records, []string{"client names"}, 0)
	if err != nil || failed[0] != nil || failed[1] != nil {
		t.Fatalf("redaction failed: %v %v", err, failed)
	}
	if title != "Pilot closed" || got[0] != "Closed the pilot with [client] today." || got[1] != records[1] {
		t.Errorf("title %q, records %q", title, got)
	}
	if !strings.Contains((*l.prompts)[0], "TITLE: ") {
		t.Errorf("the redaction isn't asked for a headline:\n%s", (*l.prompts)[0])
	}
	_, _, title, err = RedactRecords(newFake("<<record 1>>\nClosed the pilot with [client] today.\n<<record 2>>\nNext step: send the invoice."), records, []string{"client names"}, 0)
	if err != nil || title != "" {
		t.Errorf("an answer without a headline: title %q, %v", title, err)
	}
}
