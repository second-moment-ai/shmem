package qa

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderLatest(t *testing.T) {
	for _, c := range []struct {
		in      string
		want    bool
		wantErr bool
	}{
		{"", false, false},
		{"1", true, false},
		{"0", false, false},
		{" true ", true, false},
		{"yes", false, true},
	} {
		got, err := ParseReaderLatest(c.in)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%q = %v, %v", c.in, got, err)
		}
	}
}

func TestFormatContextDated(t *testing.T) {
	facts := []types.Fact{
		{ID: "b", Content: "second", Timestamp: time.Date(2026, 3, 4, 10, 5, 0, 0, time.UTC)},
		{ID: "a", Content: "first", Timestamp: time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)},
	}
	own := newOwnership(nil, false)
	plain, _ := formatContext(facts, 0, nil, nil, own, true)
	if strings.Contains(plain, "⟦1⟧ 2026/") {
		t.Fatalf("production heads carry a date:\n%s", plain)
	}
	dated, recs := formatContextDated(facts, 0, nil, nil, own, true, true)
	if !strings.Contains(dated, "⟦1⟧ 2026/03/02 09:00 first") || !strings.Contains(dated, "⟦2⟧ 2026/03/04 10:05 second") {
		t.Fatalf("dated heads missing:\n%s", dated)
	}
	if len(recs) != 2 || recs[0].ID != "a" {
		t.Fatalf("records %v", recs)
	}
	// Only the heads change: the rest of the context is the same.
	undated := strings.NewReplacer("2026/03/02 09:00", "09:00", "2026/03/04 10:05", "10:05").Replace(dated)
	if undated != plain {
		t.Fatalf("dated context differs beyond the heads:\n%s\n---\n%s", dated, plain)
	}
	unnum, _ := formatContextDated(facts, 0, nil, nil, own, false, true)
	if !strings.Contains(unnum, "[2026/03/02 09:00] first") {
		t.Fatalf("unnumbered dated head missing:\n%s", unnum)
	}
}

func TestWithLatestClause(t *testing.T) {
	for _, qt := range []QuestionType{QuestionDefault, QuestionTemporal, QuestionAggregative, QuestionPreference, QuestionKnowledgeUpdate} {
		ctx := "⟦1⟧ 2026/01/01 10:00 a fact\n\nContext:\nliteral text in a fact"
		p := BuildCitedPrompt("Q?", ctx, qt, "2026/01/02", false)
		got := withLatestClause(p)
		if strings.Count(got, latestClause) != 1 {
			t.Fatalf("%s: clause count", qt)
		}
		ci, li := strings.Index(got, "\n\nContext:\n"), strings.Index(got, latestClause)
		if li > ci {
			t.Fatalf("%s: clause after the context header", qt)
		}
		if strings.Replace(got, "\n\n"+latestClause, "", 1) != p {
			t.Fatalf("%s: prompt changed beyond the clause", qt)
		}
		if !strings.HasSuffix(got, "Question: Q?\n"+strings.SplitN(p, "Question: Q?\n", 2)[1]) {
			t.Fatalf("%s: tail changed", qt)
		}
	}
	var e *Experiment
	if e.readerLatest() {
		t.Fatal("nil experiment is on")
	}
}
