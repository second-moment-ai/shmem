package qa

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderDedup(t *testing.T) {
	for in, want := range map[string]bool{"": false, "1": true, "0": false} {
		if got, err := ParseReaderDedup(in); err != nil || got != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	if _, err := ParseReaderDedup("x"); err == nil {
		t.Error("bad value accepted")
	}
	if (&Experiment{}).readerDedup() != nil {
		t.Error("off is on")
	}
}

func dedupFacts() []types.Fact {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	long := "The nightly build of the payments service failed at the integration step because the staging database was unreachable for several minutes"
	return []types.Fact{
		{ID: "1", Content: long + " this morning.", Source: types.SourceLLM, Timestamp: ts, Metadata: map[string]string{}},
		{ID: "2", Content: "The deploy window is two hours.", Source: types.SourceLLM, Timestamp: ts.Add(time.Minute), Metadata: map[string]string{}},
		{ID: "3", Content: long + " again today.", Source: types.SourceLLM, Timestamp: ts.Add(48 * time.Hour), Metadata: map[string]string{}},
	}
}

func TestReaderDedupAsk(t *testing.T) {
	run := func(exp *Experiment) (*scriptLLM, Result, *AskTrace) {
		p, _ := newTestPipeline(t, dedupFacts(), "")
		s := &scriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"It failed ⟦1⟧", "It failed ⟦1⟧ ⟦2⟧"}}
		p.LLM = s
		tr := &AskTrace{TopK: 100}
		res, err := p.Ask("why did the nightly build fail and how long is the deploy window?", 10, nil, AskOptions{Experiment: exp, Trace: tr})
		if err != nil {
			t.Fatal(err)
		}
		return s, res, tr
	}
	off, offRes, _ := run(&Experiment{ReaderVerify: true})
	on, onRes, tr := run(&Experiment{ReaderVerify: true, ReaderDedup: true})
	if len(offRes.FactIDs) != 3 || strings.Count(contextOf(t, off.prompts[0]), "⟦") != 3 {
		t.Fatalf("production sent %v", offRes.FactIDs)
	}
	if len(on.prompts) != 2 {
		t.Fatalf("%d calls", len(on.prompts))
	}
	for i, p := range on.prompts {
		ctx := contextOf(t, p)
		// The newest of the pair is shown, with the note; the other is gone.
		if strings.Count(ctx, "⟦") != 2 || !strings.Contains(ctx, "again today.\n[+1 similar facts not shown]") || strings.Contains(ctx, "this morning") {
			t.Fatalf("call %d context:\n%s", i+1, ctx)
		}
	}
	if len(onRes.FactIDs) != 2 || len(tr.ReaderDedupCollapsed) != 1 || tr.ReaderDedupCollapsed[0] != (NearDupCollapsed{ID: "1", Into: "3"}) {
		t.Fatalf("ids %v collapsed %v", onRes.FactIDs, tr.ReaderDedupCollapsed)
	}
	// Citations name the stored fact, without the note.
	for _, c := range onRes.Citations {
		if strings.Contains(c.Title, "similar facts") {
			t.Fatalf("citation carries the note: %q", c.Title)
		}
	}
	if len(onRes.Citations) == 0 {
		t.Fatal("no citations")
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
