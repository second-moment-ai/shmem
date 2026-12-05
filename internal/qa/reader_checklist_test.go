package qa

import (
	"fmt"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderChecklist(t *testing.T) {
	for in, want := range map[string]bool{"": false, "1": true, "0": false} {
		if got, err := ParseReaderChecklist(in); err != nil || got != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	if _, err := ParseReaderChecklist("on"); err == nil {
		t.Error("bad value accepted")
	}
}

func TestWithChecklistClause(t *testing.T) {
	for _, qt := range []QuestionType{QuestionDefault, QuestionTemporal, QuestionAggregative, QuestionPreference, QuestionKnowledgeUpdate} {
		p := BuildCitedPrompt("Q?", "⟦1⟧ 10:00 a fact\n\nContext:\nliteral", qt, "2026/01/02", false)
		got := withChecklistClause(p)
		if strings.Count(got, checklistClause) != 1 || strings.Index(got, checklistClause) > strings.Index(got, "\n\nContext:\n") {
			t.Fatalf("%s: clause missing or after the context", qt)
		}
		if strings.Replace(got, "\n\n"+checklistClause, "", 1) != p {
			t.Fatalf("%s: prompt changed beyond the clause", qt)
		}
	}
}

func TestChecklistFinal(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"Parts:\n- a: x ⟦1⟧\n\nFinal answer: x and y ⟦1⟧⟦2⟧", "x and y ⟦1⟧⟦2⟧"},
		{"Parts:\n- a\n\n**Final answer:**\nLine one ⟦1⟧.\nLine two.", "Line one ⟦1⟧.\nLine two."},
		{"Parts:\n- a\n\n## Final Answer:\nx", "x"},
		{"Final answer: draft\nParts again\nFinal answer: last", "last"},
		{"no marker at all ⟦1⟧", "no marker at all ⟦1⟧"},
		{"Parts:\n- a\nFinal answer:", "Parts:\n- a\nFinal answer:"},
		// A marker inside a line is prose, not the marker.
		{"The final answer: is x", "The final answer: is x"},
	} {
		if got := checklistFinal(c.in); got != c.want {
			t.Errorf("checklistFinal(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// Citations resolve against the kept part only.
	marked, cited := resolveCitations(checklistFinal("Parts:\n- a ⟦3⟧\nFinal answer: b ⟦2⟧"), testRecords(3))
	if marked != "b ⟦1⟧" || len(cited) != 1 || cited[0].ID != "f2" {
		t.Fatalf("marked %q cited %v", marked, cited)
	}
}

// testRecords is n facts f1..fn, as the records of a numbered context.
func testRecords(n int) []types.Fact {
	out := make([]types.Fact, n)
	for i := range out {
		out[i] = types.Fact{ID: types.FactID(fmt.Sprintf("f%d", i+1))}
	}
	return out
}
