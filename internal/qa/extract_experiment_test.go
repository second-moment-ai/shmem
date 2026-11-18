package qa

import (
	"strings"
	"testing"
)

func TestExtractAnswerExperiment(t *testing.T) {
	const bullets = "- Mountains\n- Beach\n- Forest"
	var nilExp *Experiment
	if got := nilExp.extractAnswer(bullets, QuestionDefault); got != "- Mountains" {
		t.Errorf("production default: got %q", got)
	}
	full := &Experiment{Extract: ExtractFullDefault}
	if got := full.extractAnswer(bullets, QuestionDefault); got != bullets {
		t.Errorf("full-default, default type: got %q", got)
	}
	const cot = "Reasoning here.\nAnswer: 14 days"
	if got := full.extractAnswer(cot, QuestionTemporal); got != ExtractAnswer(cot, QuestionTemporal) {
		t.Errorf("full-default must not change the temporal type: got %q", got)
	}
	if got := (&Experiment{Extract: ExtractOff}).extractAnswer(cot, QuestionTemporal); got != cot {
		t.Errorf("off: got %q", got)
	}
}

func TestWrittenPromptCarriesInstructions(t *testing.T) {
	w := instructionWriterPrompt("How many plants do I own?", "2024/01/02")
	if !strings.Contains(w, "How many plants do I own?") || !strings.Contains(w, "2024/01/02") || strings.Contains(w, "Context:") {
		t.Errorf("writer prompt: %q", w)
	}
	p := buildWrittenPrompt("Q?", "CTX", "1. Count carefully.", "2024/01/02")
	for _, want := range []string{"1. Count carefully.", "CTX", "Question: Q?", antiRefusalClause} {
		if !strings.Contains(p, want) {
			t.Errorf("answering prompt lacks %q", want)
		}
	}
}
