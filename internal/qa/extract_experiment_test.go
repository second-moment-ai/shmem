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

func TestStripAntiRefusal(t *testing.T) {
	on := &Experiment{NoAntiRefusal: true}
	var off *Experiment
	for _, qt := range []QuestionType{QuestionDefault, QuestionKnowledgeUpdate, QuestionTemporal, QuestionAggregative, QuestionPreference} {
		full := BuildPrompt("How many plants do I own?", "ctx-records", qt, "2024/01/02", false)
		if !strings.Contains(full, antiRefusalClause) {
			t.Fatalf("%s: production prompt lacks the clause", qt)
		}
		if got := off.stripAntiRefusal(full); got != full {
			t.Errorf("%s: nil experiment changed the prompt", qt)
		}
		got := on.stripAntiRefusal(full)
		if strings.Contains(got, "Not enough information") || strings.Contains(got, "unsupported premise") {
			t.Errorf("%s: clause text remains", qt)
		}
		if len(full)-len(got) < len(antiRefusalClause) || len(full)-len(got) > len(antiRefusalClause)+1 {
			t.Errorf("%s: removed %d bytes, clause is %d", qt, len(full)-len(got), len(antiRefusalClause))
		}
		if !strings.Contains(got, "ctx-records") || !strings.Contains(got, "How many plants do I own?") {
			t.Errorf("%s: context or question lost", qt)
		}
	}
}

func TestStripDoesSay(t *testing.T) {
	on := &Experiment{NoDoesSay: true}
	if !strings.Contains(antiRefusalClause, doesSaySentence) {
		t.Fatal("clause lacks the DOES-say sentence")
	}
	for _, qt := range []QuestionType{QuestionDefault, QuestionKnowledgeUpdate, QuestionTemporal, QuestionAggregative, QuestionPreference} {
		full := BuildPrompt("How many plants do I own?", "ctx-records", qt, "2024/01/02", false)
		got := on.stripAntiRefusal(full)
		if strings.Contains(got, "DOES say") {
			t.Errorf("%s: sentence remains", qt)
		}
		if !strings.Contains(got, doesSayReplacement) || !strings.Contains(got, "Not enough information") {
			t.Errorf("%s: rest of the clause lost", qt)
		}
		if len(full)-len(got) != len(doesSaySentence)-len(doesSayReplacement) {
			t.Errorf("%s: removed %d bytes", qt, len(full)-len(got))
		}
	}
}
