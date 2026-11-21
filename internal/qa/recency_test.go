package qa

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestDetectRecentWork(t *testing.T) {
	for q, want := range map[string]bool{
		"What was the last thing we did here?":       true,
		"What was the last command that failed?":     true,
		"what were we working on before lunch":       false,
		"Which branch was I working on?":             false,
		"Is the last thing on the list done?":        false,
		"When did we deploy the parser?":             false,
		"What is the last step of the build script?": false,
		"How does the cache key work":                false,
	} {
		if got := DetectRecentWork(q); got != want {
			t.Errorf("DetectRecentWork(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestExperimentRecencyGate(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	recent := "what was the last thing we did"
	other := "how does the cache key work"
	lift := &Experiment{Recency: RecencyLift, RecencyHalfLife: 24 * time.Hour}

	// Without the detector, every question gets the lift, measured from now.
	for _, q := range []string{recent, other} {
		tg := lift.router().Route(q)
		if tg.RecentWork {
			t.Errorf("%q: RecentWork set without RecencyDetect", q)
		}
		rx := lift.recallForTarget(tg, now)
		if rx == nil || rx.RecencyHalfLife != 24*time.Hour || !rx.RecencyNow.Equal(now) {
			t.Errorf("%q: recall experiment %+v", q, rx)
		}
	}
	// With it, only the questions it flags.
	det := *lift
	det.RecencyDetect = true
	if tg := det.router().Route(recent); !tg.RecentWork || det.recallForTarget(tg, now) == nil {
		t.Errorf("detector: recent-work question not lifted (%+v)", tg)
	}
	if tg := det.router().Route(other); tg.RecentWork || det.recallForTarget(tg, now) != nil {
		t.Errorf("detector: other question lifted (%+v)", tg)
	}
	// "expand" changes no recall field; zero is production.
	ex := &Experiment{Recency: RecencyExpand}
	if rx := ex.recallForTarget(ex.router().Route(recent), now); rx != nil {
		t.Errorf("expand recall experiment %+v", rx)
	}
	if (&Experiment{}).recencyFor(QuestionTarget{RecentWork: true}) != "" || (*Experiment)(nil).recencyFor(QuestionTarget{}) != "" {
		t.Error("recency on with no setting")
	}
}

// expandStore has five older facts that match the query better than three
// recent ones: "new-0" 30 minutes old, "new-1" and "new-2" 3 hours old.
func expandStore(t *testing.T, now time.Time) *Pipeline {
	t.Helper()
	var facts []types.Fact
	for i := 0; i < 5; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("old-%d", i)), Content: "parquet writer parquet flush", Source: types.SourceLLM,
			Timestamp: now.Add(-time.Duration(40+i) * 24 * time.Hour), Metadata: map[string]string{}})
	}
	for i, age := range []time.Duration{30 * time.Minute, 3 * time.Hour, 3 * time.Hour} {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("new-%d", i)), Content: "parquet notes from the session, and more words", Source: types.SourceLLM,
			Timestamp: now.Add(-age), Metadata: map[string]string{}})
	}
	facts = append(facts, types.Fact{ID: "unrelated", Content: "lunch order", Source: types.SourceLLM, Timestamp: now, Metadata: map[string]string{}})
	p, _ := newTestPipeline(t, facts, "ok")
	return p
}

func TestExperimentRecencyExpand(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := expandStore(t, now)
	q := "parquet flush"
	ask := func(budget int, e *Experiment) ([]string, *AskTrace) {
		tr := &AskTrace{}
		res, err := p.Ask(q, budget, nil, AskOptions{Now: now, MaxFactsExplicit: true, Trace: tr, Experiment: e})
		if err != nil {
			t.Fatal(err)
		}
		return res.FactIDs, tr
	}
	base, _ := ask(4, nil)
	if !strings.HasPrefix(base[0], "old-") {
		t.Fatalf("baseline should rank the older, better-matching facts first: %v", base)
	}

	// Budget 4: the hour holds one match, six hours three; neither fills
	// it, so every window runs and the unfiltered recall fills the rest.
	got, tr := ask(4, &Experiment{Recency: RecencyExpand})
	if len(got) != 4 || got[0] != "new-0" || !slices.Equal(sortedCopy(got[1:3]), []string{"new-1", "new-2"}) || !strings.HasPrefix(got[3], "old-") {
		t.Fatalf("expanded = %v", got)
	}
	var labels []string
	for _, r := range tr.Recalls {
		labels = append(labels, r.Label)
	}
	if len(labels) != len(RecencyWindows)+1 || labels[0] != "expand 1h0m0s" || labels[len(labels)-1] != "unfiltered" {
		t.Fatalf("recalls %v", labels)
	}
	if slices.Contains(got, "unrelated") {
		t.Fatalf("a window counted the floor's padding: %v", got)
	}

	// Budget 3: the six-hour window fills it, and the search stops there.
	got, tr = ask(3, &Experiment{Recency: RecencyExpand})
	if got[0] != "new-0" || !slices.Equal(sortedCopy(got[1:]), []string{"new-1", "new-2"}) {
		t.Fatalf("filled = %v", got)
	}
	if len(tr.Recalls) != 2 || tr.FallbackReason != "expanded" {
		t.Fatalf("filled: recalls %+v reason %q", tr.Recalls, tr.FallbackReason)
	}

	// The detector gate leaves this question alone.
	if same, _ := ask(4, &Experiment{Recency: RecencyExpand, RecencyDetect: true}); !slices.Equal(same, base) {
		t.Fatalf("gated = %v, want %v", same, base)
	}
}

func TestRecentWorkTopic(t *testing.T) {
	for q, want := range map[string]string{
		"What was the last thing we did on the parser?": "thing we did on the parser?",
		"Before lunch, what was the last  build?":       "Before lunch, build?",
		"What was the last?":                            "",
		"  what was the last ... ":                      "",
		"How does the cache key work":                   "How does the cache key work",
	} {
		if got := RecentWorkTopic(q); got != want {
			t.Errorf("RecentWorkTopic(%q) = %q, want %q", q, got, want)
		}
	}
}

// topicStore has four facts from the last half hour on another topic, two
// on the question's topic from three hours ago, and five older ones on the
// topic.
func topicStore(t *testing.T, now time.Time) *Pipeline {
	t.Helper()
	var facts []types.Fact
	for i := 0; i < 4; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("other-%d", i)), Content: "what was the last lunch order, the last one", Source: types.SourceLLM,
			Timestamp: now.Add(-time.Duration(10+i) * time.Minute), Metadata: map[string]string{}})
	}
	for i := 0; i < 2; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("topic-%d", i)), Content: "parquet flush fixed in the session", Source: types.SourceLLM,
			Timestamp: now.Add(-3 * time.Hour), Metadata: map[string]string{}})
	}
	for i := 0; i < 5; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("old-%d", i)), Content: "parquet writer parquet flush", Source: types.SourceLLM,
			Timestamp: now.Add(-time.Duration(40+i) * 24 * time.Hour), Metadata: map[string]string{}})
	}
	p, _ := newTestPipeline(t, facts, "ok")
	return p
}

func TestExperimentRecencyExpandTopic(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := topicStore(t, now)
	q := "What was the last parquet flush?"
	ask := func(q string, e *Experiment) []string {
		res, err := p.Ask(q, 4, nil, AskOptions{Now: now, MaxFactsExplicit: true, Experiment: e})
		if err != nil {
			t.Fatal(err)
		}
		return res.FactIDs
	}
	// The whole question: the newest half hour fills the budget with the
	// other topic.
	got := ask(q, &Experiment{Recency: RecencyExpand, RecencyDetect: true})
	for _, id := range got {
		if !strings.HasPrefix(id, "other-") {
			t.Fatalf("expand = %v, want the other topic only", got)
		}
	}
	// The topic: the windows hold the topic's recent facts, and the
	// unfiltered recall (whole question) fills the rest.
	got = ask(q, &Experiment{Recency: RecencyExpandTopic, RecencyDetect: true})
	if len(got) != 4 || !slices.Equal(sortedCopy(got[:2]), []string{"topic-0", "topic-1"}) {
		t.Fatalf("expand-topic = %v", got)
	}
	// No topic left: as "expand".
	if a, b := ask("What was the last?", &Experiment{Recency: RecencyExpandTopic}), ask("What was the last?", &Experiment{Recency: RecencyExpand}); !slices.Equal(a, b) {
		t.Fatalf("no topic: expand-topic %v, expand %v", a, b)
	}
	// The control searches the topic with no recency: the same facts as
	// asking for the topic alone.
	if c, want := ask(q, &Experiment{Recency: RecencyTopic, RecencyDetect: true}), ask("parquet flush?", nil); !slices.Equal(c, want) {
		t.Fatalf("topic = %v, want %v", c, want)
	}
	// Off for a question the detector does not flag.
	for _, form := range []string{RecencyExpandTopic, RecencyExpandPartial, RecencyExpandTopicPartial, RecencyTopic} {
		if got, want := ask("parquet flush", &Experiment{Recency: form, RecencyDetect: true}), ask("parquet flush", nil); !slices.Equal(got, want) {
			t.Fatalf("%s gated off = %v, want %v", form, got, want)
		}
	}
}

func TestExperimentRecencyExpandPartial(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := 0; i < 12; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("new-%02d", i)), Content: "parquet notes from the session, and more words", Source: types.SourceLLM,
			Timestamp: now.Add(-time.Duration(10+i) * time.Minute), Metadata: map[string]string{}})
	}
	for i := 0; i < 5; i++ {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("old-%d", i)), Content: "parquet writer parquet flush", Source: types.SourceLLM,
			Timestamp: now.Add(-time.Duration(40+i) * 24 * time.Hour), Metadata: map[string]string{}})
	}
	p, _ := newTestPipeline(t, facts, "ok")
	ask := func(budget int, e *Experiment) []string {
		res, err := p.Ask("parquet flush", budget, nil, AskOptions{Now: now, MaxFactsExplicit: true, Experiment: e})
		if err != nil {
			t.Fatal(err)
		}
		return res.FactIDs
	}
	// "expand": the hour holds twelve matches, short of 14, so they all
	// come first.
	got := ask(14, &Experiment{Recency: RecencyExpand})
	for _, id := range got[:12] {
		if !strings.HasPrefix(id, "new-") {
			t.Fatalf("expand = %v", got)
		}
	}
	// "-partial": the windows fill the first ten places, the unfiltered
	// ranking (older, better matches first) the rest.
	got = ask(14, &Experiment{Recency: RecencyExpandPartial})
	if len(got) != 14 {
		t.Fatalf("partial = %v", got)
	}
	for i, id := range got {
		if (i < RecencyPartialPlaces) != strings.HasPrefix(id, "new-") {
			t.Fatalf("partial place %d = %s: %v", i+1, id, got)
		}
	}
	// A budget within the ten places: as "expand".
	if a, b := ask(6, &Experiment{Recency: RecencyExpandPartial}), ask(6, &Experiment{Recency: RecencyExpand}); !slices.Equal(a, b) {
		t.Fatalf("budget 6: partial %v, expand %v", a, b)
	}
}
