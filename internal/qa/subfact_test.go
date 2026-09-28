package qa

import (
	"fmt"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSelectRelevantSlice_SmallContentUnchanged(t *testing.T) {
	c := "We converted the note to Airtable on March 3rd."
	if got := SelectRelevantSlice("when did we convert to airtable", c, 1000); got != c {
		t.Fatalf("small content should pass through unchanged, got %q", got)
	}
}

func TestSelectRelevantSlice_KeepsRelevantChunkFromLargeFact(t *testing.T) {
	// A big haystack of filler with one relevant paragraph buried in it.
	var b strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "Filler paragraph %d about unrelated cooking recipes and gardening tips.\n\n", i)
	}
	needle := "On March 3rd we migrated the meeting note into an Airtable base for tracking."
	b.WriteString(needle + "\n\n")
	for i := 400; i < 800; i++ {
		fmt.Fprintf(&b, "More filler paragraph %d about weather and traffic.\n\n", i)
	}
	content := b.String()
	if types.EstimateTokens(content) < 5000 {
		t.Fatal("test fixture should be large")
	}

	out := SelectRelevantSlice("when did we migrate the note to Airtable?", content, 500)

	if !strings.Contains(out, "Airtable base for tracking") {
		t.Fatalf("relevant needle should be selected; got:\n%s", out)
	}
	if types.EstimateTokens(out) > 500 {
		t.Fatalf("slice must fit the 500-token budget, got %d tokens", types.EstimateTokens(out))
	}
	// It must be a genuine slice, not most of the input: the fixture is huge
	// (~14k tokens) and the budget is 500, so the output should be a small
	// fraction of the content.
	if len(out) > len(content)/10 {
		t.Fatalf("output should be a small slice of the input; got %d of %d chars", len(out), len(content))
	}
}

func TestSelectRelevantSlice_FormatAgnostic(t *testing.T) {
	// No paragraph breaks, no English prose, no whitespace-delimited words —
	// a dense blob of identifiers where the old word/stopword/paragraph
	// matcher would treat the whole thing as one unsplittable chunk. The
	// sliding-window subtoken matcher should still locate the needle.
	var b strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&b, "k%d=v%d;", i, i*7)
	}
	b.WriteString("connString=postgres://user:pw@db.internal:5432/prod_airtable_sync;")
	for i := 6000; i < 12000; i++ {
		fmt.Fprintf(&b, "k%d=v%d;", i, i*7)
	}
	content := b.String()

	out := SelectRelevantSlice("what is the prod_airtable_sync connString", content, 300)
	if !strings.Contains(out, "prod_airtable_sync") {
		t.Fatalf("needle identifier should be located in a delimiter-free blob; got:\n%.200s", out)
	}
	if types.EstimateTokens(out) > 300 {
		t.Fatalf("must fit budget; got %d tokens", types.EstimateTokens(out))
	}
}

func TestSelectRelevantSlice_BudgetInvariant(t *testing.T) {
	// Even with many matching chunks, output must never exceed the budget.
	var b strings.Builder
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&b, "Airtable migration note %d: converted a record to Airtable.\n\n", i)
	}
	out := SelectRelevantSlice("airtable migration", b.String(), 300)
	if types.EstimateTokens(out) > 300 {
		t.Fatalf("budget invariant violated: %d tokens > 300", types.EstimateTokens(out))
	}
}

func TestSelectRelevantSlice_NoMatchFallsBackToHead(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 500; i++ {
		fmt.Fprintf(&b, "Paragraph %d about quantum chromodynamics.\n\n", i)
	}
	content := b.String()
	out := SelectRelevantSlice("unrelated xylophone marmalade", content, 200)
	if types.EstimateTokens(out) > 220 { // head fallback + small elision marker
		t.Fatalf("fallback should still respect budget, got %d tokens", types.EstimateTokens(out))
	}
	if !strings.HasPrefix(strings.TrimSpace(out), "Paragraph 0") {
		t.Fatalf("no-match fallback should return the head; got start %q", out[:40])
	}
}
