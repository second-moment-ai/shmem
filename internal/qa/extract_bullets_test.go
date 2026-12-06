package qa

import "testing"

func TestExtractAnswerBullets(t *testing.T) {
	cases := []struct {
		name, in string
		qt       QuestionType
		want     string
	}{
		{"dash list kept whole", "- Jam: $225 [1]\n- Eggs: $150 [2]\n- Honey: $120 [3]", QuestionDefault,
			"- Jam: $225 [1] - Eggs: $150 [2] - Honey: $120 [3]"},
		{"star list, total after", "* Jam: $225\n* Eggs: $150\n\nTotal: $375", QuestionDefault,
			"Jam: $225  Eggs: $150 Total: $375"},
		{"preamble kept", "Here is what you earned:\n\n- Jam: $225\n- Eggs: $150", QuestionDefault,
			"Here is what you earned: - Jam: $225 - Eggs: $150"},
		{"single bullet then text", "- Jam: $225\n\nThat is the only sale recorded.", QuestionKnowledgeUpdate,
			"- Jam: $225 That is the only sale recorded."},
		{"bullet glyph", "• Mountains\n• Beach", QuestionDefault, "• Mountains • Beach"},
		{"nested items", "- Trip A\n  - 600 miles\n- Trip B", QuestionDefault, "- Trip A - 600 miles - Trip B"},
		// Unchanged from production:
		{"plain first line", "You earned $495 in total [1].\n\n- Jam: $225\n- Eggs: $150", QuestionDefault,
			"You earned $495 in total [1]."},
		{"numbered list", "1. Jam\n2. Eggs\n\nTotal: 2", QuestionDefault, "1. Jam 2. Eggs"},
		{"bold is not a bullet", "**Chicago**\nShe moved there.", QuestionDefault, "Chicago"},
		{"divider is not a bullet", "---\nChicago", QuestionDefault, "Chicago"},
		{"temporal unchanged", "- Step one\n- Step two\nAnswer: 14 days", QuestionTemporal, "14 days"},
		{"empty", "", QuestionDefault, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ExtractAnswerBullets(c.in, c.qt); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// A reply that does not open with a bullet list extracts exactly as
// production does, for every type.
func TestExtractAnswerBulletsMatchesProductionOtherwise(t *testing.T) {
	replies := []string{
		"Chicago [1].",
		"The answer:\nChicago",
		"1. A\n2. B",
		"Reasoning.\nAnswer: 3",
		"The user would prefer hiking.",
		"Paris\n- a later bullet",
	}
	for _, qt := range []QuestionType{QuestionDefault, QuestionKnowledgeUpdate, QuestionTemporal, QuestionAggregative, QuestionPreference} {
		for _, r := range replies {
			if got, want := ExtractAnswerBullets(r, qt), ExtractAnswer(r, qt); got != want {
				t.Errorf("%s %q: got %q, production %q", qt, r, got, want)
			}
		}
	}
	// Under the preference, temporal and aggregative rules a bullet reply
	// is production's too.
	for _, qt := range []QuestionType{QuestionTemporal, QuestionAggregative, QuestionPreference} {
		r := "- a\n- b"
		if got, want := ExtractAnswerBullets(r, qt), ExtractAnswer(r, qt); got != want {
			t.Errorf("%s bullets: got %q, production %q", qt, got, want)
		}
	}
}

func TestExtractBulletsRouter(t *testing.T) {
	const reply = "- Mountains\n- Beach"
	var prod *Experiment
	pt := prod.router().Route("Where did I go on holiday?")
	if got := pt.extractAnswer(reply); got != "- Mountains" {
		t.Fatalf("production: got %q", got)
	}
	e := &Experiment{Extract: ExtractListBullets}
	bt := e.router().Route("Where did I go on holiday?")
	if bt.Extract != ExtractBulletsWhole {
		t.Fatalf("Extract = %q", bt.Extract)
	}
	if got := bt.extractAnswer(reply); got != "- Mountains - Beach" {
		t.Fatalf("bullets: got %q", got)
	}
	// Only the extraction changes.
	bt.Extract = pt.Extract
	if bt.Summary() != pt.Summary() || bt.PromptType != pt.PromptType || bt.RetrievalType != pt.RetrievalType {
		t.Fatalf("bullets changed another stage: %+v vs %+v", bt, pt)
	}
}
