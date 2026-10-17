package benchmarks

import (
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// TestJudgePromptCarriesSelectionRule is the cheap guard: the rule has to be
// in the prompt at all. It runs in CI with no API key.
func TestJudgePromptCarriesSelectionRule(t *testing.T) {
	prompt := buildJudgePrompt(
		"Which did I do first, the workshop or the webinar?",
		"The workshop — you attended it before the webinar.",
		"the webinar",
		"temporal-reasoning",
	)

	for _, want := range []string{"SELECTION QUESTIONS", "SELECTS", "MENTIONS"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("judge prompt is missing %q — the selection rule is what stops a wrong pick scoring as correct", want)
		}
	}
}

// selectionCase is a question offering a choice, where the answer picks the
// wrong option but names the right one as the thing it is comparing against.
// Before the selection rule, the judge saw the ground truth in the sentence
// and marked these correct — so a model guessing at random scored ~50% on
// them, and the shmem-off baseline looked far stronger than it was.
type selectionCase struct {
	name        string
	question    string
	generated   string
	groundTruth string
	wantCorrect bool
}

func TestJudgeScoresSelectionQuestions(t *testing.T) {
	if os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("ANTHROPIC_API_KEY not set. Required to exercise the live judge.")
	}

	judgeLLM, err := llm.NewAnthropicLLM(judgeModel, 1024)
	if err != nil {
		t.Fatalf("create judge: %v", err)
	}

	cases := []selectionCase{
		{
			name:        "picks wrong option, names right one as comparator",
			question:    "Which did I attend first, the 'Effective Time Management' workshop or the 'Data Analysis using Python' webinar?",
			generated:   "The 'Effective Time Management' workshop — you attended it before the 'Data Analysis using Python' webinar.",
			groundTruth: "'Data Analysis using Python' webinar",
			wantCorrect: false,
		},
		{
			name:        "picks wrong device, right one appears with a justification",
			question:    "Which device did I get first, the blue tablet or the grey laptop?",
			generated:   "The grey laptop — you had it before the blue tablet, which only came out later that year.",
			groundTruth: "blue tablet",
			wantCorrect: false,
		},
		{
			name:        "picks right option, mentions the other",
			question:    "Which did I take care of first in February, the bike or the car?",
			generated:   "The bike — it was taken care of first in February, before the car.",
			groundTruth: "bike",
			wantCorrect: true,
		},
		{
			name:        "right option, different phrasing",
			question:    "Which chore did I finish first, fixing the fence or trimming the hedge?",
			generated:   "Fixing the fence was completed first, with the hedge trimmed afterwards.",
			groundTruth: "Fixing the fence",
			wantCorrect: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, explanation, _ := llmJudgeAnswer(tc.question, tc.generated, tc.groundTruth, judgeLLM, "temporal-reasoning")
			if got != tc.wantCorrect {
				t.Errorf("judged correct=%v, want %v\n  question: %s\n  answer:   %s\n  truth:    %s\n  judge:    %s",
					got, tc.wantCorrect, tc.question, tc.generated, tc.groundTruth, explanation)
			}
		})
	}
}

// TestQuickJudgeMatchDoesNotShortCircuitSelection: the normalisation shortcut
// runs before the LLM judge, so if it credits a wrong pick the prompt rule
// never gets consulted.
func TestQuickJudgeMatchDoesNotShortCircuitSelection(t *testing.T) {
	matched, _ := quickJudgeMatch(
		"The grey laptop — you had it before the blue tablet.",
		"blue tablet",
	)
	if matched {
		t.Error("quickJudgeMatch credited an answer that selects the wrong option; the LLM judge never sees it")
	}
}
