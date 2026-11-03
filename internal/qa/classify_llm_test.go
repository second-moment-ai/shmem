package qa

import (
	"errors"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// labelLLM answers every Generate with a fixed reply (or error) and counts calls.
type labelLLM struct {
	*llm.MockLLM
	reply string
	err   error
	calls int
}

func (l *labelLLM) Generate(string) (string, error) { l.calls++; return l.reply, l.err }
func (l *labelLLM) CanGenerate() bool               { return true }

func TestParseClassLabel(t *testing.T) {
	cases := map[string]QuestionType{
		"temporal":                QuestionTemporal,
		"  Knowledge-Update\n":    QuestionKnowledgeUpdate,
		"Label: aggregative.":     QuestionAggregative,
		"**preference**":          QuestionPreference,
		"default (a single fact)": QuestionDefault,
	}
	for in, want := range cases {
		if got, ok := parseClassLabel(in); !ok || got != want {
			t.Errorf("parseClassLabel(%q) = %q,%v, want %q", in, got, ok, want)
		}
	}
	if _, ok := parseClassLabel("I think this is about time"); ok {
		t.Error("an unknown label parsed")
	}
}

func TestClassifySelectsClassifier(t *testing.T) {
	q := "Where did I park the car on the trip to the lake?" // regex: default
	t.Setenv(envClassifier, "")
	l := &labelLLM{MockLLM: llm.NewMockLLM(), reply: "temporal"}
	p := &Pipeline{LLM: l}
	if qt, c := p.classify(q); qt != QuestionDefault || c != ClassifierRegex || l.calls != 0 {
		t.Errorf("unset: got %q via %q with %d calls, want regex default and no call", qt, c, l.calls)
	}

	t.Setenv(envClassifier, ClassifierLLM)
	if qt, c := p.classify(q); qt != QuestionTemporal || c != ClassifierLLM {
		t.Errorf("llm: got %q via %q", qt, c)
	}
	if _, _ = p.classify(q); l.calls != 1 {
		t.Errorf("second classify made %d calls, want the cached label", l.calls)
	}

	for _, bad := range []*labelLLM{
		{MockLLM: llm.NewMockLLM(), err: errors.New("boom")},
		{MockLLM: llm.NewMockLLM(), reply: "no idea"},
	} {
		p := &Pipeline{LLM: bad}
		q := "Which city did I fly to for the wedding? " + bad.reply // distinct cache key
		if qt, c := p.classify(q); qt != ClassifyQuestion(q) || c != ClassifierLLMFallback {
			t.Errorf("fallback: got %q via %q", qt, c)
		}
	}

	self := &labelLLM{MockLLM: llm.NewMockLLM(), reply: "default"}
	if qt, c := (&Pipeline{LLM: self}).classify("What do you know about me?"); qt != QuestionSelf || c != ClassifierRegex || self.calls != 0 {
		t.Errorf("self: got %q via %q with %d calls", qt, c, self.calls)
	}
}
