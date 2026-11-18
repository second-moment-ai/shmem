package qa

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestClassifyQuestion_Self(t *testing.T) {
	for _, q := range []string{
		"what do you know about me?",
		"What do you know about me",
		"who am I?",
		"tell me about myself",
		"how much do you remember about me?",
		"what have you learned about me so far?",
	} {
		if got := ClassifyQuestion(q); got != QuestionSelf {
			t.Errorf("ClassifyQuestion(%q) = %q, want self", q, got)
		}
	}
	for _, q := range []string{
		"what is shmem?",
		"how many books did I read?",
		"when did we ship v0.3.8?",
		"tell me about the release process",
	} {
		if got := ClassifyQuestion(q); got == QuestionSelf {
			t.Errorf("ClassifyQuestion(%q) = self, want non-self", q)
		}
	}
}

func selfFact(id, user, content string, src types.Source, ts time.Time) types.Fact {
	return types.Fact{ID: types.FactID(id), Content: content, Source: src, Timestamp: ts,
		CallerUser: user, OwnerUser: user, Metadata: map[string]string{}}
}

// A self-question surfaces the asker's own facts even when they share no
// keywords with it. At a 1-fact budget, keyword recall would pick bob's
// fact (it matches "know" and "about"); alice's wins only when she is the
// asker.
func TestPipeline_SelfQuestionSurfacesAskerFacts(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		selfFact("alice-1", "alice", "I hike on weekends and prefer trail running.", types.SourceUser, ts),
		selfFact("bob-1", "bob", "I don't know much about our database schema.", types.SourceUser, ts.Add(time.Minute)),
		selfFact("bob-2", "bob", "We shipped the Vertex provider in v0.3.3.", types.SourceUser, ts.Add(2*time.Minute)),
	}

	p, cap := newTestPipeline(t, facts, "trail runner")
	if _, err := p.Ask("what do you know about me?", 1, nil, AskOptions{Asker: []string{"alice"}, MaxFactsExplicit: true}); err != nil {
		t.Fatalf("Ask (asker): %v", err)
	}
	if !strings.Contains(cap.lastPrompt, "I hike on weekends") {
		t.Errorf("asker's own fact not surfaced:\n%s", cap.lastPrompt)
	}

	p2, cap2 := newTestPipeline(t, facts, "n/a")
	if _, err := p2.Ask("what do you know about me?", 1, nil, AskOptions{MaxFactsExplicit: true}); err != nil {
		t.Fatalf("Ask (no asker): %v", err)
	}
	if strings.Contains(cap2.lastPrompt, "I hike on weekends") {
		t.Errorf("without an asker, alice's fact should not be forced in:\n%s", cap2.lastPrompt)
	}
}

// The sampled facts go through the same gates as keyword recall: the
// caller's filter and the verbatim-question drop exclude facts outright,
// and tool output and past answers are left out of the sample, so they can
// reach the prompt only as keyword backfill, behind the asker's statements.
func TestPipeline_SelfQuestionAskerFactsAreFiltered(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		selfFact("kept", "alice", "I maintain the billing service.", types.SourceUser, ts),
		selfFact("private", "alice", "PRIVATE: my salary negotiation notes.", types.SourceUser, ts.Add(time.Minute)),
		selfFact("echo", "alice", "What do you know about me?", types.SourceUser, ts.Add(2*time.Minute)),
		selfFact("tool", "alice", "[Bash] ls -la\ntotal 0", types.SourceTool, ts.Add(3*time.Minute)),
		selfFact("answer", "alice", "[Bash] shmem ask \"who am I\"", types.SourceUser, ts.Add(4*time.Minute)),
	}
	p, cap := newTestPipeline(t, facts, "n/a")
	noPrivate := func(f types.Fact) bool { return !strings.HasPrefix(f.Content, "PRIVATE") }
	res, err := p.Ask("What do you know about me?", 10, noPrivate, AskOptions{Asker: []string{"alice"}, MaxFactsExplicit: true})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if len(res.FactIDs) == 0 || res.FactIDs[0] != "kept" {
		t.Errorf("FactIDs = %v, want the asker's statement first\n%s", res.FactIDs, cap.lastPrompt)
	}
	for _, id := range res.FactIDs {
		if id == "private" || id == "echo" {
			t.Errorf("FactIDs = %v, want no %s", res.FactIDs, id)
		}
	}
}

// A long history is sampled across its whole span, not just its newest
// facts: the newest N describe the last hour, not the person.
func TestPipeline_SelfQuestionSpreadsAcrossHistory(t *testing.T) {
	ts := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for d := 0; d < 100; d++ {
		facts = append(facts, selfFact(fmt.Sprintf("day-%03d", d), "alice",
			fmt.Sprintf("Note from day %d.", d), types.SourceUser, ts.AddDate(0, 0, d)))
	}
	p, _ := newTestPipeline(t, facts, "n/a")
	res, err := p.Ask("who am I?", 5, nil, AskOptions{Asker: []string{"alice"}, MaxFactsExplicit: true})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if len(res.FactIDs) != 5 {
		t.Fatalf("FactIDs = %v, want 5", res.FactIDs)
	}
	oldest := res.FactIDs[len(res.FactIDs)-1]
	if res.FactIDs[0] < "day-080" || oldest > "day-020" {
		t.Errorf("FactIDs = %v, want a spread from the first to the last fifth of the history", res.FactIDs)
	}
}

// A time window that holds none of the asker's facts falls back to their
// whole history, as keyword recall does.
func TestPipeline_SelfQuestionEmptyWindowFallsBack(t *testing.T) {
	now := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		selfFact("old", "alice", "I moved to Lisbon last spring.", types.SourceUser, now.AddDate(0, -2, 0)),
		// Inside the window and keyword-relevant, so keyword recall picks it.
		selfFact("bob", "bob", "I learned about the deploy this morning.", types.SourceUser, now.Add(-time.Hour)),
	}
	p, _ := newTestPipeline(t, facts, "n/a")
	res, err := p.Ask("what have you learned about me in the last 2 hours?", 1, nil,
		AskOptions{Now: now, Asker: []string{"alice"}, MaxFactsExplicit: true})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if fmt.Sprint(res.FactIDs) != "[old]" {
		t.Errorf("FactIDs = %v, want [old]", res.FactIDs)
	}
}
