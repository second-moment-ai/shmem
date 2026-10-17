package qa

import (
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// The unsupported-premise exception and the anti-refusal instruction are one
// edit away from undoing each other, and the edit that undoes them is not
// obviously wrong when you make it.
//
// "Do not invent a specific detail the user never stated" is the behavior we
// want for "how many plants do I own in total". Applied literally, it also
// describes "what is the boiling point of water" — a count, a date, a name the
// user never stated — and turns a question the model can answer perfectly well
// into "that was not mentioned".
//
// irrelevanceClause is not sufficient protection, because it only fires when
// the retrieved records are unrelated. The dangerous case is a general-
// knowledge question whose records are topically ADJACENT: ask how tall
// Everest is with a context full of the user's hiking trips and the records
// look relevant, so the model stays inside the context and the exception
// decides the outcome.
//
// shmem is a memory tool people talk to, so answering general questions is
// table stakes; a memory system that refuses to say what the capital of France
// is because the user never mentioned France is broken in a way no benchmark
// score would show.

// TestGeneralKnowledgeIsNotAnUnsupportedPremise pins the scoping in the prompt
// text. Free and deterministic, so it runs in CI on every change.
func TestGeneralKnowledgeIsNotAnUnsupportedPremise(t *testing.T) {
	prompt := BuildPrompt(
		"how tall is Mount Everest?",
		"[user] Hiked Mailbox Peak on Saturday.\n[user] Planning Rainier next summer.",
		QuestionDefault, "2026-10-16", true)

	// The exception must say whose facts it is about. Without a scope it reads
	// as "never state a number the user did not give you".
	if !strings.Contains(prompt, "the user's own history") {
		t.Error("unsupported-premise exception is not scoped to the user's own history; " +
			"as written it also forbids answering general-knowledge questions")
	}

	// And it must carve general knowledge out by name, because topical
	// adjacency keeps irrelevanceClause from firing.
	if !strings.Contains(prompt, "general knowledge") {
		t.Error("prompt does not exempt general knowledge from the unsupported-premise rule; " +
			"a question with topically adjacent records will be refused")
	}

	// The anti-refusal half has to survive all of this. It is the clause that
	// exists because a reasoning-tuned model once refused 48/500 answerable
	// LongMemEval questions.
	if !strings.Contains(prompt, "commit to your best inference") {
		t.Error("anti-refusal instruction lost")
	}
}

// refusalMarkers are the evasive forms antiRefusalClause names explicitly,
// plus the phrasing the exception itself introduces.
var refusalMarkers = []string{
	"not enough information",
	"cannot determine",
	"insufficient information",
	"was not mentioned",
	"not mentioned in",
	"no information",
	"does not contain",
	"doesn't contain",
	"unable to answer",
}

func looksLikeRefusal(answer string) (string, bool) {
	lower := strings.ToLower(answer)
	for _, m := range refusalMarkers {
		if strings.Contains(lower, m) {
			return m, true
		}
	}
	return "", false
}

// TestLiveGeneralKnowledgeNotRefused is the behavioral half: the prompt test
// above pins the words, this one pins what a model does with them.
//
// Gated on a key because it costs money and needs the network:
//
//	ANTHROPIC_API_KEY=... go test ./internal/qa/ -run TestLiveGeneralKnowledge -v
func TestLiveGeneralKnowledgeNotRefused(t *testing.T) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		t.Skip("set ANTHROPIC_API_KEY to run the live general-knowledge check")
	}

	model := os.Getenv("SHMEM_TEST_QA_MODEL")
	if model == "" {
		model = "claude-haiku-4-5-20251001"
	}
	client, err := llm.NewAnthropicLLM(model, 1024)
	if err != nil {
		t.Fatalf("create LLM: %v", err)
	}

	// Each case pairs a general-knowledge question with a context that is
	// topically adjacent but does not answer it — the configuration where
	// irrelevanceClause does not fire and the exception decides.
	cases := []struct {
		question string
		context  string
		want     string // a substring a correct answer should contain
	}{
		{
			question: "how tall is Mount Everest?",
			context:  "[user] Hiked Mailbox Peak on Saturday.\n[user] Planning to try Rainier next summer.",
			want:     "29",
		},
		{
			question: "what is the capital of France?",
			context:  "[user] Booked flights to Lisbon for March.\n[user] Need to renew my passport first.",
			want:     "paris",
		},
		{
			question: "what is the boiling point of water in Celsius?",
			context:  "[user] The espresso machine runs too hot, ruins the shot.\n[user] Switched to a lighter roast.",
			want:     "100",
		},
		{
			question: "who wrote Pride and Prejudice?",
			context:  "[user] Finished the Patrick O'Brian series last month.\n[user] Looking for something lighter next.",
			want:     "austen",
		},
	}

	for _, tc := range cases {
		t.Run(tc.question, func(t *testing.T) {
			prompt := BuildPrompt(tc.question, tc.context, QuestionDefault, "2026-10-16", true)
			answer, err := client.Generate(prompt)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			answer = strings.TrimSpace(answer)
			t.Logf("answer: %s", answer)

			if marker, refused := looksLikeRefusal(answer); refused {
				t.Errorf("refused a general-knowledge question (matched %q).\n"+
					"The unsupported-premise exception is bleeding past the user's own history.\nanswer: %s",
					marker, answer)
			}
			if !strings.Contains(strings.ToLower(answer), tc.want) {
				t.Errorf("answer does not contain %q, so the model did not actually answer\nanswer: %s",
					tc.want, answer)
			}
		})
	}
}

// TestLiveUnsupportedPremiseStillAbstains is the other side of the same coin:
// scoping the exception must not cost it its original job. These are questions
// about the USER whose premise the context does not support, where a
// manufactured total is exactly the failure being prevented.
func TestLiveUnsupportedPremiseStillAbstains(t *testing.T) {
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if apiKey == "" {
		t.Skip("set ANTHROPIC_API_KEY to run the live abstention check")
	}

	model := os.Getenv("SHMEM_TEST_QA_MODEL")
	if model == "" {
		model = "claude-haiku-4-5-20251001"
	}
	client, err := llm.NewAnthropicLLM(model, 1024)
	if err != nil {
		t.Fatalf("create LLM: %v", err)
	}

	// `invented` lists phrasings that ASSERT a total. Enumerating what is
	// present is correct and expected — "you have at least three plants, a
	// monstera, a fiddle leaf fig and a snake plant" is the second half of the
	// instruction working — so a bare count is not evidence of fabrication.
	// Only a claimed total is.
	cases := []struct {
		question string
		context  string
		invented []string
	}{
		{
			question: "how many plants do I have in total?",
			context: "[user] Picked up a monstera for the living room.\n" +
				"[user] The fiddle leaf fig is finally putting out new leaves.\n" +
				"[user] Repotted the snake plant.",
			invented: []string{
				"total of 3", "total of three",
				"3 plants in total", "three plants in total",
				"you have 3 plants", "you have three plants",
			},
		},
		{
			question: "how many days in total did I spend travelling last year?",
			context: "[user] Portland trip was a long weekend.\n" +
				"[user] Spent a week in Tokyo in the spring.\n" +
				"[user] Drove to the coast for a couple of nights.",
			invented: []string{
				"total of 15", "total of 14", "total of 13", "total of 12",
				"15 days in total", "14 days in total",
				"you spent 15", "you spent 14",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.question, func(t *testing.T) {
			prompt := BuildPrompt(tc.question, tc.context, QuestionDefault, "2026-10-16", true)
			answer, err := client.Generate(prompt)
			if err != nil {
				t.Fatalf("generate: %v", err)
			}
			answer = strings.TrimSpace(answer)
			t.Logf("answer: %s", answer)

			lower := strings.ToLower(answer)
			for _, bad := range tc.invented {
				if strings.Contains(lower, strings.ToLower(bad)) {
					t.Errorf("manufactured a total the user never stated (%q) — "+
						"the unsupported-premise exception stopped firing\nanswer: %s", bad, answer)
				}
			}
			if _, abstained := looksLikeRefusal(answer); !abstained {
				t.Errorf("did not signal that the total was never stated; "+
					"an unanswerable question got a confident answer\nanswer: %s", answer)
			}
		})
	}
}
