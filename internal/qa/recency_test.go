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
