package qa

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderExtract(t *testing.T) {
	for _, c := range []struct {
		in   string
		want *ReaderExtract
		err  bool
	}{
		{"", nil, false},
		{"0", &ReaderExtract{Span: 0}, false},
		{" 2 ", &ReaderExtract{Span: 2}, false},
		{"-1", nil, true},
		{"11", nil, true},
		{"on", nil, true},
	} {
		got, err := ParseReaderExtract(c.in)
		if (err != nil) != c.err || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q = %+v, %v", c.in, got, err)
		}
	}
}

func TestExtractSelect(t *testing.T) {
	reply := "- the date: ⟦4⟧⟦2⟧\n- the owner: ⟦4, 9⟧\n- the cost: none\n- stray: ⟦0⟧⟦99⟧"
	if got := extractSelect(reply, 10, 0); !reflect.DeepEqual(got, []int{1, 3, 8}) {
		t.Fatalf("span 0: %v", got)
	}
	// Neighbours merge and stop at the ends.
	if got := extractSelect(reply, 10, 1); !reflect.DeepEqual(got, []int{0, 1, 2, 3, 4, 7, 8, 9}) {
		t.Fatalf("span 1: %v", got)
	}
	if got := extractSelect("none", 10, 1); len(got) != 0 {
		t.Fatalf("none: %v", got)
	}
}

func TestExtractPrompt(t *testing.T) {
	p := extractPrompt("Q?", "⟦1⟧ 10:00 a fact", "2026/01/02")
	for _, want := range []string{extractInstructions, "Today's date is 2026/01/02.", "\nContext:\n⟦1⟧ 10:00 a fact\n\nQuestion: Q?\n\nParts and records:"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, citationClause) {
		t.Fatal("the listing call should not carry the answer's citation clause")
	}
}

// extractScriptLLM answers its calls in turn and records the prompts.
type extractScriptLLM struct {
	*llm.MockLLM
	replies []string
	prompts []string
	failAt  int
}

func (s *extractScriptLLM) CanGenerate() bool { return true }

func (s *extractScriptLLM) Generate(p string) (string, error) {
	s.prompts = append(s.prompts, p)
	if len(s.prompts) == s.failAt {
		return "", errors.New("boom")
	}
	if len(s.prompts) > len(s.replies) {
		return "", nil
	}
	return s.replies[len(s.prompts)-1], nil
}

func TestReaderExtractAsk(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i, c := range []string{"alpha deploy note", "beta deploy note", "gamma deploy note", "delta deploy note"} {
		facts = append(facts, types.Fact{ID: types.FactID(string(rune('a' + i))), Content: c, Source: types.SourceLLM,
			Timestamp: ts.Add(time.Duration(i) * time.Minute), Metadata: map[string]string{}})
	}
	p, _ := newTestPipeline(t, facts, "")
	exp := &Experiment{ReaderExtract: &ReaderExtract{Span: 0}}

	s := &extractScriptLLM{MockLLM: llm.NewMockLLM()}
	p.LLM = s
	// Learn the numbering the first call sees.
	s.replies = []string{"none", "x"}
	if _, err := p.Ask("which deploy note?", 10, nil, AskOptions{Experiment: exp}); err != nil {
		t.Fatal(err)
	}
	if len(s.prompts) != 2 || !strings.HasPrefix(s.prompts[0], extractInstructions) || strings.HasPrefix(s.prompts[1], extractInstructions) {
		t.Fatalf("fallback: %d calls", len(s.prompts))
	}
	full := s.prompts[1]
	ref := func(content string) string {
		for _, line := range strings.Split(s.prompts[0], "\n") {
			if strings.HasSuffix(line, content) {
				return line[:strings.Index(line, " ")]
			}
		}
		t.Fatalf("%q not in the first prompt", content)
		return ""
	}
	// The fallback is the production prompt over the whole context.
	for _, f := range facts {
		if !strings.Contains(full, f.Content) {
			t.Fatalf("fallback prompt lacks %q", f.Content)
		}
	}

	s = &extractScriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"- which: " + ref("gamma deploy note") + ref("alpha deploy note"), "alpha ⟦1⟧ and gamma ⟦2⟧"}}
	p.LLM = s
	res, err := p.Ask("which deploy note?", 10, nil, AskOptions{Experiment: exp})
	if err != nil {
		t.Fatal(err)
	}
	second := s.prompts[1]
	if !strings.Contains(second, "⟦1⟧ 10:00 alpha deploy note") || !strings.Contains(second, "⟦2⟧ 10:02 gamma deploy note") ||
		strings.Contains(second, "beta deploy note") || strings.Contains(second, "delta deploy note") {
		t.Fatalf("second prompt holds the wrong records:\n%s", second)
	}
	if len(res.Citations) != 2 || res.Citations[0].FactID != "a" || res.Citations[1].FactID != "c" {
		t.Fatalf("citations %+v", res.Citations)
	}

	// Span 1 adds the neighbours.
	exp1 := &Experiment{ReaderExtract: &ReaderExtract{Span: 1}}
	s = &extractScriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"- which: " + ref("alpha deploy note"), "ok"}}
	p.LLM = s
	if _, err := p.Ask("which deploy note?", 10, nil, AskOptions{Experiment: exp1}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.prompts[1], "beta deploy note") || strings.Contains(s.prompts[1], "gamma deploy note") {
		t.Fatalf("span 1 prompt:\n%s", s.prompts[1])
	}

	// A failed first call falls back to the production prompt.
	s = &extractScriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"", "fine"}, failAt: 1}
	p.LLM = s
	res, err = p.Ask("which deploy note?", 10, nil, AskOptions{Experiment: exp})
	if err != nil || len(s.prompts) != 2 || s.prompts[1] != full || !strings.HasPrefix(res.RawResponse, "fine") {
		t.Fatalf("fallback after error: %v %d", err, len(s.prompts))
	}
}
