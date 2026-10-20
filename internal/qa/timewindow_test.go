package qa

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestExtractTimeWindow(t *testing.T) {
	zone := time.FixedZone("UTC-7", -7*60*60)
	// A Monday evening, the case where the rolling reading of "last week"
	// missed nearly all of the week the asker meant.
	now := time.Date(2026, 10, 19, 18, 30, 0, 0, zone)
	day := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, zone) }

	tests := []struct {
		question      string
		since, before time.Time
		exact         bool
	}{
		{"what did we work on last week?", day(12), day(19), false},
		{"what did we decide yesterday", day(18), day(19), false},
		{"anything new today?", day(19), time.Time{}, false},
		{"what shipped this week", day(19), time.Time{}, false},
		{"what changed in the last week", now.AddDate(0, 0, -7), time.Time{}, false},
		{"what changed over the past week", now.AddDate(0, 0, -7), time.Time{}, false},
		{"what has the team been doing recently?", now.AddDate(0, 0, -14), time.Time{}, false},
		{"what did I work on lately", now.AddDate(0, 0, -14), time.Time{}, false},
		{"what did we do last month", day(1).AddDate(0, -1, 0), day(1), false},
		{"what did I say just now", now.Add(-time.Hour), time.Time{}, false},
		{"errors in the last 3 hours", now.Add(-3 * time.Hour), time.Time{}, true},
		{"what happened in the past 2 days", now.AddDate(0, 0, -2), time.Time{}, true},
		{"what did I do in the last 2 weeks", now.AddDate(0, 0, -14), time.Time{}, true},
		{"what did we say 30 minutes ago", now.Add(-35 * time.Minute), now.Add(-25 * time.Minute), true},
	}
	for _, tt := range tests {
		w, ok := extractTimeWindow(tt.question, now)
		if !ok {
			t.Errorf("%q: no window, want %v to %v", tt.question, tt.since, tt.before)
			continue
		}
		if !w.Since.Equal(tt.since) || !w.Before.Equal(tt.before) || w.Exact != tt.exact {
			t.Errorf("%q: got %v to %v exact=%v, want %v to %v exact=%v",
				tt.question, w.Since, w.Before, w.Exact, tt.since, tt.before, tt.exact)
		}
	}

	for _, q := range []string{
		"I just want to know what shmem is",
		"what did we just decide about the schema",
		"how does recall ranking work",
	} {
		if w, ok := extractTimeWindow(q, now); ok {
			t.Errorf("%q: got window %+v, want none", q, w)
		}
	}
}

func TestStartOfWeek_Sunday(t *testing.T) {
	sunday := time.Date(2026, 10, 18, 23, 0, 0, 0, time.UTC)
	if got, want := startOfWeek(sunday), time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("startOfWeek(Sunday) = %v, want %v", got, want)
	}
}

func TestMergeWindowFirst(t *testing.T) {
	facts := func(ids ...string) []types.Fact {
		out := make([]types.Fact, len(ids))
		for i, id := range ids {
			out[i] = types.Fact{ID: types.FactID(id)}
		}
		return out
	}
	ids := func(fs []types.Fact) string {
		parts := make([]string, len(fs))
		for i, f := range fs {
			parts[i] = string(f.ID)
		}
		return strings.Join(parts, ",")
	}

	tests := []struct {
		name              string
		inWindow, overall []types.Fact
		n                 int
		want              string
	}{
		{"half each", facts("w1", "w2", "w3"), facts("o1", "o2", "o3"), 4, "w1,w2,o1,o2"},
		{"shared facts count once", facts("w1", "o1"), facts("o1", "o2", "o3"), 4, "w1,o1,o2,o3"},
		{"spare room goes back to the window", facts("w1", "w2", "w3"), facts("o1"), 4, "w1,w2,o1,w3"},
		{"empty window", nil, facts("o1", "o2"), 4, "o1,o2"},
		{"odd budget favors the window", facts("w1", "w2"), facts("o1", "o2"), 3, "w1,w2,o1"},
	}
	for _, tt := range tests {
		if got := ids(mergeWindowFirst(tt.inWindow, tt.overall, tt.n)); got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
}

// A soft phrase must not drop the facts outside its window. Before, "last
// week" asked on Monday Oct 19 filtered to Oct 5 18:00 – Oct 12 18:00: the
// Oct 8 fact fell inside, so every other fact was removed, including the
// one from the week the asker meant.
func TestAsk_SoftWindowKeepsFactsOutsideIt(t *testing.T) {
	now := time.Date(2026, 10, 19, 18, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "in-window", Content: "benchmark: reran the retrieval benchmark with the new tokenizer", Source: types.SourceUser,
			Timestamp: time.Date(2026, 10, 15, 10, 0, 0, 0, time.UTC), Metadata: map[string]string{}},
		{ID: "earlier", Content: "benchmark: set up the long-context benchmark comparison harness", Source: types.SourceUser,
			Timestamp: time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC), Metadata: map[string]string{}},
	}
	p, cap := newTestPipeline(t, facts, "ok")
	res, err := p.Ask("what benchmark work did we do last week?", 10, nil, AskOptions{Now: now})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	for _, want := range []string{"reran the retrieval benchmark", "long-context benchmark comparison harness"} {
		if !strings.Contains(cap.lastPrompt, want) {
			t.Errorf("prompt is missing %q:\n%s", want, cap.lastPrompt)
		}
	}
	if res.TimeWindow == nil || res.TimeWindow.Exact || res.TimeWindow.Phrase != "last week" {
		t.Fatalf("TimeWindow = %+v, want the soft \"last week\" window", res.TimeWindow)
	}
	if d := res.TimeWindow.Describe(); !strings.Contains(d, "Mon Oct 12 00:00 to Mon Oct 19 00:00") {
		t.Errorf("Describe() = %q, want the calendar week", d)
	}
}

// An exact window still filters, and says so when it had to widen.
func TestAsk_ExactWindow(t *testing.T) {
	now := time.Date(2026, 10, 19, 18, 0, 0, 0, time.UTC)
	recent := types.Fact{ID: "recent", Content: "deploy: rolled out the hotfix", Source: types.SourceUser,
		Timestamp: now.Add(-time.Hour), Metadata: map[string]string{}}
	old := types.Fact{ID: "old", Content: "deploy: first rollout of the service", Source: types.SourceUser,
		Timestamp: now.AddDate(0, 0, -10), Metadata: map[string]string{}}

	p, cap := newTestPipeline(t, []types.Fact{recent, old}, "ok")
	res, err := p.Ask("what deploy happened in the last 3 hours?", 10, nil, AskOptions{Now: now})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if strings.Contains(cap.lastPrompt, "first rollout") {
		t.Errorf("exact window let in a fact from outside it:\n%s", cap.lastPrompt)
	}
	if res.TimeWindow == nil || !res.TimeWindow.Exact || res.TimeWindow.Widened {
		t.Errorf("TimeWindow = %+v, want exact and not widened", res.TimeWindow)
	}

	p, cap = newTestPipeline(t, []types.Fact{old}, "ok")
	res, err = p.Ask("what deploy happened in the last 3 hours?", 10, nil, AskOptions{Now: now})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if !strings.Contains(cap.lastPrompt, "first rollout") {
		t.Errorf("empty exact window did not fall back to all of memory:\n%s", cap.lastPrompt)
	}
	if res.TimeWindow == nil || !res.TimeWindow.Widened {
		t.Errorf("TimeWindow = %+v, want widened", res.TimeWindow)
	}
	if d := res.TimeWindow.Describe(); !strings.Contains(d, "searched all of it") {
		t.Errorf("Describe() = %q, want it to say the window was widened", d)
	}
}

// The caller's filter runs before the window decisions. An exact window
// holding only facts the caller can't see is empty for this caller, so Ask
// widens instead of answering from nothing.
func TestAsk_ExactWindowJudgesOnlyVisibleFacts(t *testing.T) {
	now := time.Date(2026, 10, 19, 18, 0, 0, 0, time.UTC)
	inProject := func(name string) func(types.Fact) bool {
		return func(f types.Fact) bool { return f.Metadata["project"] == name }
	}
	facts := []types.Fact{
		{ID: "other", Content: "deploy: rolled out the hotfix", Source: types.SourceUser,
			Timestamp: now.Add(-time.Hour), Metadata: map[string]string{"project": "other"}},
		{ID: "mine", Content: "deploy: first rollout of the service", Source: types.SourceUser,
			Timestamp: now.AddDate(0, 0, -10), Metadata: map[string]string{"project": "mine"}},
	}
	p, cap := newTestPipeline(t, facts, "ok")
	res, err := p.Ask("what deploy happened in the last 3 hours?", 10, inProject("mine"), AskOptions{Now: now})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if !strings.Contains(cap.lastPrompt, "first rollout") {
		t.Errorf("window held only another project's fact, but Ask did not widen:\n%s", cap.lastPrompt)
	}
	if res.TimeWindow == nil || !res.TimeWindow.Widened {
		t.Errorf("TimeWindow = %+v, want widened", res.TimeWindow)
	}
}

// A self-question with a soft phrase splits the asker's own sample the same
// way: a busy window can't take every slot.
func TestAsk_SelfQuestionSoftWindowKeepsOlderFacts(t *testing.T) {
	now := time.Date(2026, 10, 19, 18, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := 0; i < 6; i++ {
		facts = append(facts, selfFact(fmt.Sprintf("recent-%d", i), "alice",
			fmt.Sprintf("I reviewed pull request number %d today.", i), types.SourceUser, now.Add(-time.Duration(i+1)*time.Hour)))
	}
	for i := 0; i < 6; i++ {
		facts = append(facts, selfFact(fmt.Sprintf("old-%d", i), "alice",
			fmt.Sprintf("I hike trail number %d on weekends.", i), types.SourceUser, now.AddDate(0, -2, -i)))
	}

	p, cap := newTestPipeline(t, facts, "ok")
	_, err := p.Ask("what have you learned about me recently?", 4, nil,
		AskOptions{Now: now, Asker: []string{"alice"}, MaxFactsExplicit: true})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if !strings.Contains(cap.lastPrompt, "I hike trail") {
		t.Errorf("in-window facts crowded out all of the asker's older facts:\n%s", cap.lastPrompt)
	}
	if !strings.Contains(cap.lastPrompt, "I reviewed pull request") {
		t.Errorf("no in-window fact reached the prompt:\n%s", cap.lastPrompt)
	}
}
