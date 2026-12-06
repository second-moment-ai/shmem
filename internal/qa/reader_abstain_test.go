package qa

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

func TestParseReaderAbstain(t *testing.T) {
	for in, want := range map[string]bool{"": false, "1": true, "0": false} {
		if got, err := ParseReaderAbstain(in); err != nil || got != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	if _, err := ParseReaderAbstain("x"); err == nil {
		t.Error("bad value accepted")
	}
}

func TestAbstainClausePlacement(t *testing.T) {
	exp := &Experiment{ReaderAbstain: true}
	for _, qt := range []QuestionType{QuestionDefault, QuestionKnowledgeUpdate, QuestionTemporal, QuestionAggregative, QuestionPreference} {
		for _, concise := range []bool{false, true} {
			base := BuildCitedPrompt("Q?", "⟦1⟧ 10:00 a fact", qt, "2026/01/02", concise)
			got := exp.withReaderAbstainClause(base)
			if strings.Replace(got, "\n\n"+abstainClause, "", 1) != base {
				t.Fatalf("type %v: more than the clause changed", qt)
			}
			if i, j := strings.Index(got, abstainClause), strings.Index(got, "\n\nContext:\n"); i < 0 || i > j {
				t.Fatalf("type %v: clause not before the context", qt)
			}
		}
	}
	if (&Experiment{}).withReaderAbstainClause("x") != "x" || (*Experiment)(nil).withReaderAbstainClause("x") != "x" {
		t.Fatal("off changed the prompt")
	}
	if withClauseBeforeContext("no context", "c") != "no context\n\nc" {
		t.Fatal("fallback")
	}
}

func TestReaderAbstainAsk(t *testing.T) {
	run := func(exp *Experiment) *scriptLLM {
		p, _ := newTestPipeline(t, verifyFacts(), "")
		s := &scriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"Tuesdays ⟦1⟧", "Tuesdays ⟦1⟧, for two hours ⟦2⟧"}}
		p.LLM = s
		if _, err := p.Ask("when is the deploy?", 10, nil, AskOptions{Experiment: exp}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	off := run(&Experiment{ReaderVerify: true})
	on := run(&Experiment{ReaderVerify: true, ReaderAbstain: true})
	if len(on.prompts) != 2 {
		t.Fatalf("%d calls", len(on.prompts))
	}
	for i := range on.prompts {
		if strings.Replace(on.prompts[i], "\n\n"+abstainClause, "", 1) != off.prompts[i] || !strings.Contains(on.prompts[i], abstainClause) {
			t.Fatalf("call %d: not the production prompt plus the clause", i+1)
		}
	}
}
