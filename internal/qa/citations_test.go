package qa

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func recordsN(n int) []types.Fact {
	out := make([]types.Fact, n)
	for i := range out {
		out[i] = types.Fact{ID: types.FactID(string(rune('a' + i)))}
	}
	return out
}

func citedIDs(cited []types.Fact) string {
	var ids []string
	for _, f := range cited {
		ids = append(ids, string(f.ID))
	}
	return strings.Join(ids, ",")
}

func TestResolveCitationsRenumbersByFirstAppearance(t *testing.T) {
	raw := "Retries were capped at 3 ⟦4⟧. The cause was a retry storm ⟦2⟧⟦4⟧. Owner was Bob ⟦2,5⟧."
	marked, cited := resolveCitations(raw, recordsN(5))
	if want := "Retries were capped at 3 ⟦1⟧. The cause was a retry storm ⟦2⟧⟦1⟧. Owner was Bob ⟦2⟧⟦3⟧."; marked != want {
		t.Errorf("marked:\n got %q\nwant %q", marked, want)
	}
	if want := "Retries were capped at 3 [1]. The cause was a retry storm [2][1]. Owner was Bob [2][3]."; RenderCitations(marked) != want {
		t.Errorf("rendered:\n got %q\nwant %q", RenderCitations(marked), want)
	}
	if got := citedIDs(cited); got != "d,b,e" {
		t.Errorf("cited = %s, want d,b,e", got)
	}
}

// Variants models produce: spaces inside the brackets, ";" or ", "
// between grouped numbers.
func TestResolveCitationsToleratesVariants(t *testing.T) {
	raw := "A ⟦ 2 ⟧, B ⟦1, 3⟧, C ⟦3;2⟧."
	marked, cited := resolveCitations(raw, recordsN(3))
	if got := RenderCitations(marked); got != "A [1], B [2][3], C [3][1]." {
		t.Errorf("got %q", got)
	}
	if got := citedIDs(cited); got != "b,a,c" {
		t.Errorf("cited = %s", got)
	}
}

func TestResolveCitationsDropsInvalidReferences(t *testing.T) {
	raw := "First claim ⟦9⟧. Second claim ⟦0⟧⟦2⟧. Third ⟦3,12⟧."
	marked, cited := resolveCitations(raw, recordsN(3))
	if got := RenderCitations(marked); got != "First claim. Second claim [1]. Third [2]." {
		t.Errorf("got %q", got)
	}
	if got := citedIDs(cited); got != "b,c" {
		t.Errorf("cited = %s", got)
	}
}

// Plain bracketed numbers in the reply are text, not citations: only the
// ⟦n⟧ form is parsed.
func TestResolveCitationsIgnoresSquareBrackets(t *testing.T) {
	raw := "Use xs[1] and see [2] in `ys[2]` ⟦2⟧."
	marked, cited := resolveCitations(raw, recordsN(2))
	if got := RenderCitations(marked); got != "Use xs[1] and see [2] in `ys[2]` [1]." {
		t.Errorf("got %q", got)
	}
	if got := citedIDs(cited); got != "b" {
		t.Errorf("cited = %s", got)
	}
}

func TestResolveCitationsKeepsSpaceBeforeSurvivingReference(t *testing.T) {
	marked, _ := resolveCitations("Kept ⟦9⟧⟦3⟧ here, gone ⟦8⟧.", recordsN(3))
	if got := RenderCitations(marked); got != "Kept [1] here, gone." {
		t.Errorf("got %q", got)
	}
}

func TestResolveCitationsCollapsesRepeats(t *testing.T) {
	marked, _ := resolveCitations("A ⟦1⟧⟦1⟧ and B ⟦1,1⟧.", recordsN(1))
	if got := RenderCitations(marked); got != "A [1] and B [1]." {
		t.Errorf("got %q", got)
	}
}

// The extracted answer keeps the rendered markers.
func TestCitationMarkersSurviveExtractAnswer(t *testing.T) {
	marked, _ := resolveCitations("Step 1: found it ⟦3⟧.\nAnswer: **42** ⟦3⟧⟦1⟧", recordsN(3))
	if got := ExtractAnswer(RenderCitations(marked), QuestionTemporal); got != "42 [1][2]" {
		t.Errorf("extracted = %q, want %q", got, "42 [1][2]")
	}
	if d := ExtractAnswer("Paris [2].", QuestionDefault); d != "Paris [2]." {
		t.Errorf("default extraction = %q", d)
	}
}

func TestStripCitations(t *testing.T) {
	cases := map[string]string{
		"Paris [1].":                      "Paris.",
		"Paris [1][3], then Rome [2][4].": "Paris, then Rome.",
		"Answer: 42 [12]":                 "Answer: 42",
		"Stray ⟦7⟧ and ⟦2, 9⟧ refs.":      "Stray and refs.",
		"no markers here":                 "no markers here",
		"args[0] stays [1]":               "args[0] stays",
	}
	for in, want := range cases {
		if got := StripCitations(in); got != want {
			t.Errorf("StripCitations(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatContextNumberedLabelsInRenderedOrder(t *testing.T) {
	base := time.Date(2026, 3, 2, 14, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "late", Content: "second", Source: types.SourceUser, Timestamp: base.Add(24 * time.Hour)},
		{ID: "early", Content: "first", Source: types.SourceUser, Timestamp: base},
	}
	ctx, records := FormatContextNumbered(facts, 0, nil, nil)
	if !strings.Contains(ctx, "⟦1⟧ 14:00 first") || !strings.Contains(ctx, "⟦2⟧ 14:00 second") {
		t.Errorf("context not labeled in rendered order:\n%s", ctx)
	}
	if len(records) != 2 || records[0].ID != "early" || records[1].ID != "late" {
		t.Errorf("records = %v", records)
	}
	if plain := FormatContext(facts, 0); strings.Contains(plain, "⟦") {
		t.Errorf("unnumbered context gained references:\n%s", plain)
	}
}

func TestBuildCitedPromptAsksForReferences(t *testing.T) {
	for _, qt := range []QuestionType{QuestionDefault, QuestionTemporal, QuestionAggregative, QuestionPreference, QuestionKnowledgeUpdate} {
		if p := BuildCitedPrompt("q", "ctx", qt, "", false); !strings.Contains(p, citationClause) || !strings.Contains(p, stampClause) {
			t.Errorf("%s: cited prompt lacks the citation clause", qt)
		}
		if p := BuildPrompt("q", "ctx", qt, "", true); strings.Contains(p, citationClause) {
			t.Errorf("%s: benchmark prompt asks for citations", qt)
		}
	}
}

func TestCitationTitle(t *testing.T) {
	f := types.Fact{Content: "\n## Runner-7 retry storm\nmore detail"}
	if got := citationTitle(f); got != "Runner-7 retry storm" {
		t.Errorf("title from content = %q", got)
	}
	f.Metadata = map[string]string{"title": "Explicit title"}
	if got := citationTitle(f); got != "Explicit title" {
		t.Errorf("title from metadata = %q", got)
	}
	long := types.Fact{Content: strings.Repeat("x", 200)}
	if got := citationTitle(long); len([]rune(got)) != citationTitleMax || !strings.HasSuffix(got, "…") {
		t.Errorf("long title = %q", got)
	}
}

func TestFormatSources(t *testing.T) {
	now := time.Date(2026, 9, 10, 0, 0, 0, 0, time.Local)
	cites := []Citation{
		{N: 1, FactID: "8f2c1a3b-0000-4000-8000-000000000001", Title: "Runner-7 retry storm: capped retries at 3",
			Created: time.Date(2026, 9, 2, 14, 10, 0, 0, time.Local), Project: "billing", Repo: "github.com/acme/billing"},
		{N: 2, FactID: "1234abcd-0000-4000-8000-000000000002", Title: "Deploy freeze",
			Created: time.Date(2025, 12, 1, 9, 5, 0, 0, time.Local), Project: "default", From: "priya"},
	}
	want := `Sources
  [1] Runner-7 retry storm: capped retries at 3
      Sep 2 14:10 · billing · github.com/acme/billing
      8f2c1a3b…
  [2] Deploy freeze
      Dec 1 2025 09:05 · from priya
      1234abcd…`
	if got := FormatSources(cites, now, false); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := FormatSources(cites, now, true); !strings.Contains(got, "8f2c1a3b-0000-4000-8000-000000000001") {
		t.Errorf("full ids missing:\n%s", got)
	}
	linked := []Citation{{N: 1, FactID: "8f2c1a3b-0000-4000-8000-000000000001", Title: "t", URL: "http://127.0.0.1:8706/#/fact/8f2c1a3b-0000-4000-8000-000000000001"}}
	if got := FormatSources(linked, now, false); got != "Sources\n  [1] t\n      http://127.0.0.1:8706/#/fact/8f2c1a3b-0000-4000-8000-000000000001" {
		t.Errorf("linked source:\n%s", got)
	}
	if FormatSources(nil, now, false) != "" {
		t.Error("no citations should render nothing")
	}
}

// End to end through Pipeline.Ask: the prompt labels the records, and the
// model's references come back renumbered with citations for the cited
// facts.
func TestAskReturnsCitations(t *testing.T) {
	memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	base := time.Date(2026, 9, 2, 14, 10, 0, 0, time.UTC)
	if _, err := memDB.Insert("runner retry storm: capped runner retries at 3", types.SourceUser, base,
		map[string]string{types.StampRepo: "github.com/acme/billing", types.StampBranch: "fix/retry-cap", types.StampHost: "laptop"}); err != nil {
		t.Fatal(err)
	}
	if _, err := memDB.Insert("runner pool sized to 12 workers", types.SourceUser, base.Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}

	cap := newCaptureLLM("Retries are capped at 3 ⟦1⟧ on a pool of 12 ⟦2⟧⟦7⟧.")
	p, err := NewPipeline(memDB, cap)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Ask("what about the runner retries and the runner pool?", 10, nil, AskOptions{MaxFactsExplicit: true, Now: base.Add(48 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "⟦1⟧ 14:10 · github.com/acme/billing (branch fix/retry-cap) · on laptop\nrunner retry storm"
	if !strings.Contains(cap.lastPrompt, wantLine) || !strings.Contains(cap.lastPrompt, citationClause) {
		t.Fatalf("prompt lacks the labeled, stamped record %q:\n%s", wantLine, cap.lastPrompt)
	}
	if strings.Contains(cap.lastPrompt, "stamp_") || strings.Contains(cap.lastPrompt, "Records from") {
		t.Errorf("stamps went through attribution:\n%s", cap.lastPrompt)
	}
	if res.RawResponse != "Retries are capped at 3 [1] on a pool of 12 [2]." {
		t.Errorf("RawResponse = %q", res.RawResponse)
	}
	if res.MarkedResponse != "Retries are capped at 3 ⟦1⟧ on a pool of 12 ⟦2⟧." {
		t.Errorf("MarkedResponse = %q", res.MarkedResponse)
	}
	if len(res.Citations) != 2 {
		t.Fatalf("Citations = %+v", res.Citations)
	}
	c := res.Citations[0]
	if c.N != 1 || c.Title != "runner retry storm: capped runner retries at 3" || c.Repo != "github.com/acme/billing" || !c.Created.Equal(base) {
		t.Errorf("citation 1 = %+v", c)
	}
	if res.Citations[1].Title != "runner pool sized to 12 workers" {
		t.Errorf("citation 2 = %+v", res.Citations[1])
	}
}
