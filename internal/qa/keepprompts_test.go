package qa

import "testing"

// KeepPrompts gives the reader prompt the production type for a question
// the reduced lists reclassify, and changes nothing without the flag.
func TestPromptTypeKeepPrompts(t *testing.T) {
	const q = "Can you recommend a good book?"
	prod := ClassifyQuestion(q)
	reduced := classifyWith(reducedClassifier, q)
	if prod == reduced {
		t.Fatalf("question no longer separates the lists: both %s", prod)
	}
	var nilExp *Experiment
	if got := nilExp.promptType(q, prod); got != prod {
		t.Errorf("nil experiment: got %s, want %s", got, prod)
	}
	if got := (&Experiment{RegexSet: "reduced"}).promptType(q, reduced); got != reduced {
		t.Errorf("reduced: got %s, want %s", got, reduced)
	}
	if got := (&Experiment{RegexSet: "reduced", KeepPrompts: true}).promptType(q, reduced); got != prod {
		t.Errorf("reduced+KeepPrompts: got %s, want %s", got, prod)
	}
}
