package qa

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderRank(t *testing.T) {
	for _, c := range []struct {
		on, top string
		want    int
	}{{"", "", 0}, {"0", "5", 0}, {"1", "", 10}, {"1", "3", 3}} {
		if got, err := ParseReaderRank(c.on, c.top); err != nil || got != c.want {
			t.Errorf("%q %q = %d, %v; want %d", c.on, c.top, got, err, c.want)
		}
	}
	for _, c := range [][2]string{{"x", ""}, {"1", "0"}, {"1", "-2"}, {"1", "a"}} {
		if _, err := ParseReaderRank(c[0], c[1]); err == nil {
			t.Errorf("%q %q accepted", c[0], c[1])
		}
	}
}

func TestRankBlock(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	f := func(id, content string, day int) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: content, Timestamp: ts.AddDate(0, 0, day)}
	}
	// records are in date order; ranked is retrieval's order.
	records := []types.Fact{f("a", "first", 0), f("b", "\n  second line one\nline two", 1), f("c", strings.Repeat("x", 300), 2)}
	ranked := []types.Fact{records[2], f("gone", "not in the context", 3), records[0], records[1]}
	got := rankBlock(ranked, records, 2)
	want := rankBlockHeader + "\n⟦3⟧ 2026/05/29 " + strings.Repeat("x", readerRankSnippet-1) + "…\n⟦1⟧ 2026/05/27 first"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if all := rankBlock(ranked, records, 10); !strings.HasSuffix(all, "\n⟦2⟧ 2026/05/28 second line one") || strings.Count(all, "\n") != 3 {
		t.Fatalf("all:\n%s", all)
	}
	if rankBlock(nil, records, 3) != "" || withRankBlock("ctx", nil, records, 3) != "ctx" {
		t.Fatal("empty block not empty")
	}
}

// contextOf is the context block of a reader prompt.
func contextOf(t *testing.T, prompt string) string {
	t.Helper()
	_, rest, ok := strings.Cut(prompt, "\n\nContext:\n")
	if !ok {
		t.Fatalf("no context in\n%s", prompt)
	}
	ctx, _, _ := strings.Cut(rest, "\n\nQuestion: ")
	return ctx
}

func TestReaderRankAsk(t *testing.T) {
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
	on := run(&Experiment{ReaderVerify: true, ReaderRank: 1})
	if len(on.prompts) != 2 {
		t.Fatalf("%d calls", len(on.prompts))
	}
	base := contextOf(t, off.prompts[0])
	for i, p := range on.prompts {
		ctx := contextOf(t, p)
		block, rest, ok := strings.Cut(ctx, "\n\n")
		if !ok || !strings.HasPrefix(block, rankBlockHeader+"\n⟦") || strings.Count(block, "\n") != 1 {
			t.Fatalf("call %d: block\n%s", i+1, block)
		}
		// The chronological context after the block is the production one.
		if rest != base {
			t.Fatalf("call %d: context changed:\n%s\nvs\n%s", i+1, rest, base)
		}
		// Nothing outside the context changed either.
		if strings.Replace(p, block+"\n\n", "", 1) != off.prompts[i] {
			t.Fatalf("call %d: prompt differs beyond the block", i+1)
		}
	}
}
