package distill

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// fakeLLM answers every Generate with out and records the prompts.
type fakeLLM struct {
	out     string
	prompts *[]string
}

func newFake(out string) fakeLLM { return fakeLLM{out: out, prompts: &[]string{}} }

func (f fakeLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (f fakeLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (f fakeLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (f fakeLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (f fakeLLM) CanGenerate() bool                              { return true }
func (f fakeLLM) Generate(prompt string) (string, error) {
	*f.prompts = append(*f.prompts, prompt)
	return f.out, nil
}

func sessionFacts() []types.Fact {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return []types.Fact{
		{ID: "a", Source: types.SourceUser, Timestamp: t0, Content: "Why does the importer drop rows?"},
		{ID: "b", Source: types.SourceLLM, Timestamp: t0.Add(time.Minute), Content: "Tried raising the batch size; no change."},
		{ID: "c", Source: types.SourceUser, Timestamp: t0.Add(2 * time.Minute), Content: "Let's switch to streaming."},
	}
}

func TestDistillAsksForANarrative(t *testing.T) {
	l := newFake("TITLE: Importer switched to streaming\n\nThe author asked why the importer dropped rows. The agent tried a larger batch size, which changed nothing, and the author decided to switch to streaming.")
	title, body, err := Distill(l, sessionFacts(), "the importer", []string{"customer names"})
	if err != nil {
		t.Fatal(err)
	}
	if title != "Importer switched to streaming" || !strings.HasPrefix(body, "The author asked") {
		t.Errorf("title=%q body=%q", title, body)
	}
	p := (*l.prompts)[0]
	for _, want := range []string{
		"in the order it happened", "who did what", `"the author"`, `"the agent"`,
		"(user)", "(llm)", "Focus only on material related to: the importer",
		"STRICT OMISSIONS", "- customer names", "TITLE:",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	for _, gone := range []string{"## Outcome", "## Decisions", "## Dead-ends", "## Follow-ups"} {
		if strings.Contains(p, gone) {
			t.Errorf("prompt still asks for the %q section", gone)
		}
	}
}

func TestSplitTitle(t *testing.T) {
	for _, tc := range []struct{ out, title, body string }{
		{"TITLE: A thing\n\nBody text.", "A thing", "Body text."},
		{"TITLE:\nBody only.", "Untitled note", "Body only."},
		{"# Heading\n\nBody.", "Heading", "# Heading\n\nBody."},
		{"Just prose.", "Untitled note", "Just prose."},
	} {
		title, body, err := splitTitle(tc.out)
		if err != nil || title != tc.title || body != tc.body {
			t.Errorf("splitTitle(%q) = %q, %q, %v; want %q, %q", tc.out, title, body, err, tc.title, tc.body)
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
	got, err := Redact(l, text, []string{"client names", "deal amounts"})
	if err != nil || got != want {
		t.Fatalf("Redact = %q, %v; want %q", got, err, want)
	}
	p := (*l.prompts)[0]
	if !strings.Contains(p, "- client names") || !strings.Contains(p, "[client]") || !strings.Contains(p, text) {
		t.Errorf("redaction prompt lacks what to hide, the placeholders, or the text: %q", p)
	}

	for name, l := range map[string]fakeLLM{
		"declined":  newFake("CANNOT REDACT"),
		"rewritten": newFake("A client agreed to a pilot."),
	} {
		if _, err := Redact(l, text, []string{"client names"}); !errors.Is(err, ErrCannotRedact) {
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
	} {
		l := newFake(want)
		if _, err := Redact(l, tc.text, tc.hide); !errors.Is(err, ErrCannotRedact) || len(*l.prompts) != 0 {
			t.Errorf("err = %v after %d calls; want ErrCannotRedact without a call", err, len(*l.prompts))
		}
	}
}
