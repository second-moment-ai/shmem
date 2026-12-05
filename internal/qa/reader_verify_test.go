package qa

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderVerify(t *testing.T) {
	for in, want := range map[string]bool{"": false, "1": true, "0": false} {
		if got, err := ParseReaderVerify(in); err != nil || got != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	if _, err := ParseReaderVerify("x"); err == nil {
		t.Error("bad value accepted")
	}
}

func TestVerifyMaxTokens(t *testing.T) {
	for first, want := range map[int]int{0: 0, 8192: 16384, 40000: verifyMaxTokensCap} {
		if got := verifyMaxTokens(first); got != want {
			t.Errorf("verifyMaxTokens(%d) = %d, want %d", first, got, want)
		}
	}
}

func TestVerifyPrompt(t *testing.T) {
	ctx := "=== 2026/01/01 ===\n⟦1⟧ 10:00 a fact\n⟦2⟧ 10:05 another"
	p := verifyPrompt("Q?", ctx, "  draft ⟦2⟧\n", "2026/01/02", nil)
	for _, want := range []string{verifyInstructions, "Today's date is 2026/01/02.", antiRefusalClause, citationClause, stampClause,
		"\n\nContext:\n" + ctx + "\n\nQuestion: Q?\n\nDraft answer:\ndraft ⟦2⟧\n\nRevised answer:"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, p)
		}
	}
	if !strings.HasSuffix(p, "Revised answer:") {
		t.Fatal("prompt does not end with the cue")
	}
	if np := verifyPrompt("Q?", ctx, "d", "", &Experiment{NoAntiRefusal: true}); strings.Contains(np, antiRefusalClause) {
		t.Fatal("NoAntiRefusal not applied to the second call")
	}
}

// scriptLLM answers its calls in turn from replies and records the
// prompts and each call's output limit (0: the client's own); an empty
// reply with failAt set to its call is an error.
type scriptLLM struct {
	*llm.MockLLM
	replies []string
	prompts []string
	limits  []int
	failAt  int // 1-based call that errors; 0 for none
}

func (s *scriptLLM) Complete(p string) (llm.Completion, error) {
	return s.CompleteWithLimit(p, 0)
}

func (s *scriptLLM) CompleteWithLimit(p string, maxTokens int) (llm.Completion, error) {
	s.limits = append(s.limits, maxTokens)
	text, err := s.Generate(p)
	if maxTokens == 0 {
		maxTokens = 1000
	}
	return llm.Completion{Text: text, MaxTokens: maxTokens}, err
}

func (s *scriptLLM) CanGenerate() bool { return true }

func (s *scriptLLM) Generate(p string) (string, error) {
	s.prompts = append(s.prompts, p)
	n := len(s.prompts)
	if n == s.failAt {
		return "", errors.New("boom")
	}
	if n > len(s.replies) {
		return "", nil
	}
	return s.replies[n-1], nil
}

func verifyFacts() []types.Fact {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	return []types.Fact{
		{ID: "1", Content: "The deploy moved to Tuesdays.", Source: types.SourceLLM, Timestamp: ts, Metadata: map[string]string{}},
		{ID: "2", Content: "The deploy window is two hours.", Source: types.SourceLLM, Timestamp: ts.Add(time.Minute), Metadata: map[string]string{}},
	}
}

func TestReaderVerifyAsk(t *testing.T) {
	exp := &Experiment{ReaderVerify: true}

	p, _ := newTestPipeline(t, verifyFacts(), "")
	s := &scriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"Tuesdays ⟦1⟧ and Fridays ⟦2⟧", "Revised answer: Tuesdays ⟦1⟧, for two hours ⟦2⟧"}}
	p.LLM = s
	res, err := p.Ask("when is the deploy?", 10, nil, AskOptions{Experiment: exp})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.prompts) != 2 || !strings.Contains(s.prompts[1], "Draft answer:\nTuesdays ⟦1⟧ and Fridays ⟦2⟧") {
		t.Fatalf("calls %d; second prompt:\n%s", len(s.prompts), s.prompts[len(s.prompts)-1])
	}
	// The second call runs under twice the first call's output limit.
	if len(s.limits) != 2 || s.limits[0] != 0 || s.limits[1] != 2000 {
		t.Fatalf("output limits %v, want [0 2000]", s.limits)
	}
	// The second call sees the same context as the first.
	ctx1, _, _ := strings.Cut(strings.SplitN(s.prompts[0], "\n\nContext:\n", 2)[1], "\n\nQuestion: ")
	if !strings.Contains(s.prompts[1], "\n\nContext:\n"+ctx1+"\n\nQuestion: ") {
		t.Fatal("second call's context differs from the first's")
	}
	if !strings.HasPrefix(res.RawResponse, "Tuesdays [1], for two hours [2]") || len(res.Citations) != 2 {
		t.Fatalf("reply %q citations %d", res.RawResponse, len(res.Citations))
	}

	// A failed or empty second call keeps the draft.
	for _, s := range []*scriptLLM{
		{MockLLM: llm.NewMockLLM(), replies: []string{"Tuesdays ⟦1⟧"}, failAt: 2},
		{MockLLM: llm.NewMockLLM(), replies: []string{"Tuesdays ⟦1⟧", "  "}},
	} {
		p.LLM = s
		res, err := p.Ask("when is the deploy?", 10, nil, AskOptions{Experiment: exp})
		if err != nil || !strings.HasPrefix(res.RawResponse, "Tuesdays [1]") || len(s.prompts) != 2 {
			t.Fatalf("draft not kept: %q, %v, %d calls", res.RawResponse, err, len(s.prompts))
		}
	}

	// Off: one call.
	s = &scriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"Tuesdays ⟦1⟧"}}
	p.LLM = s
	if _, err := p.Ask("when is the deploy?", 10, nil); err != nil || len(s.prompts) != 1 {
		t.Fatalf("production made %d calls, %v", len(s.prompts), err)
	}
}
