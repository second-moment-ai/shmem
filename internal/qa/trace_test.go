package qa

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// classifyTable covers every pattern list, the "how many <time unit>"
// override, priority clashes between lists, and the default.
var classifyTable = []string{
	"who am I?",
	"what do you know about me?",
	"how much do you remember about me?",
	"How many projects did I work on?",
	"How many days since the last deploy?",
	"how many hours did the migration take",
	"List all the restaurants I mentioned",
	"Name all the tools I use",
	"How often do I exercise?",
	"what books did I read",
	"what has Alice bought this year",
	"which of Bob's plants survived",
	"When did I last discuss the auth refactor?",
	"What date did we start the project?",
	"How long ago was the meeting?",
	"What was the first time I mentioned Go?",
	"When was the most recent deploy?",
	"what order did the releases ship in",
	"before I moved, where did I live",
	"What should I get for lunch?",
	"Can you recommend a book?",
	"What's my favorite programming language?",
	"any tips for the trip",
	"what do you think of the plan",
	"What am I currently working on?",
	"Do I still live in San Francisco?",
	"What's the latest on the migration?",
	"what do I use these days",
	"recommend something current",
	"what is shmem?",
	"tell me about the release process",
	"",
	"   ",
	"count the latest favorite things I did yesterday",
}

func TestExplainClassifyMatchesClassifyQuestion(t *testing.T) {
	for _, q := range classifyTable {
		ct := explainClassify(q)
		if want := ClassifyQuestion(q); ct.Type != want {
			t.Errorf("explainClassify(%q).Type = %q, ClassifyQuestion = %q", q, ct.Type, want)
		}
		if ct.List == "" {
			if ct.PatternIndex != -1 || ct.Type != QuestionDefault {
				t.Errorf("explainClassify(%q) = %+v: no list but not default", q, ct)
			}
			continue
		}
		if ct.Matched == "" || !strings.Contains(q, ct.Matched) {
			t.Errorf("explainClassify(%q).Matched = %q, not in question", q, ct.Matched)
		}
	}
}

var timeFilterTable = []string{
	"what did I do in the last 15 minutes",
	"last 1 minute",
	"what happened in the last 3 hours",
	"last 2 days of work",
	"in the last 4 weeks",
	"what did I do in the past hour",
	"last hour",
	"what did I do today",
	"what happened yesterday",
	"this week's progress",
	"the past week",
	"what happened last week",
	"this month",
	"what did I do recently",
	"I just finished",
	"what was that just now",
	"10 minutes ago",
	"3 minutes ago",
	"no time phrase here",
	"when did we ship",
	"",
	"yesterday and in the last 3 hours",
}

func TestExplainTimeFilterMatchesExtractTimeFilter(t *testing.T) {
	now := time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)
	for _, q := range timeFilterTable {
		tf := explainTimeFilter(q, now)
		want := extractTimeFilter(q, now)
		if !tf.Since.Equal(want.Since) || !tf.Before.Equal(want.Before) {
			t.Errorf("explainTimeFilter(%q) = [%v, %v), extractTimeFilter = [%v, %v)", q, tf.Since, tf.Before, want.Since, want.Before)
		}
		if (tf.PatternIndex >= 0) != (tf.Matched != "") {
			t.Errorf("explainTimeFilter(%q) = %+v: index and match disagree", q, tf)
		}
	}
}

var traceNow = time.Date(2026, 6, 15, 14, 30, 0, 0, time.UTC)

// traceFacts spans the last hour, the last few hours, yesterday, and weeks
// back, with the asker's own statements, a teammate's, a fact the caller
// filter rejects, tagged facts, and a verbatim copy of one question.
func traceFacts() []types.Fact {
	var facts []types.Fact
	add := func(id, user, content string, src types.Source, ago time.Duration, meta map[string]string) {
		if meta == nil {
			meta = map[string]string{}
		}
		facts = append(facts, types.Fact{ID: types.FactID(id), Content: content, Source: src,
			Timestamp: traceNow.Add(-ago), CallerUser: user, OwnerUser: user, Metadata: meta})
	}
	for i := range 12 {
		add(fmt.Sprintf("old-%02d", i), "bob", fmt.Sprintf("parquet pushdown rollout step %d finished", i), types.SourceLLM, time.Duration(30+i)*24*time.Hour, nil)
	}
	add("y-1", "bob", "yesterday the parquet deploy failed and was rolled back", types.SourceLLM, 30*time.Hour, nil)
	add("y-2", "alice", "I fixed the parquet reader yesterday afternoon", types.SourceUser, 28*time.Hour, map[string]string{"kind": "fix"})
	add("h-1", "alice", "parquet benchmarks rerun two hours ago", types.SourceUser, 2*time.Hour, nil)
	add("h-2", "bob", "secret: the staging password rotation", types.SourceLLM, 2*time.Hour, nil)
	add("r-1", "alice", "recently switched the parquet writer to zstd", types.SourceUser, 20*time.Minute, map[string]string{"kind": "fix"})
	add("r-2", "bob", "[tool] parquet parquet parquet compaction output", types.SourceLLM, 10*time.Minute, nil)
	add("me-1", "alice", "I like trail running and live in Lisbon", types.SourceUser, 40*24*time.Hour, nil)
	add("me-2", "alice", "I currently work on the storage team", types.SourceUser, 50*24*time.Hour, nil)
	add("echo", "alice", "how did the parquet rollout go?", types.SourceUser, 5*24*time.Hour, nil)
	return facts
}

var askTraceQuestions = []string{
	"how did the parquet rollout go?",
	"what did I change recently on parquet",
	"what happened with parquet yesterday",
	"parquet work in the last 3 hours",
	"when did the parquet pushdown rollout finish",
	"what do you know about me?",
	"what is my current team",
	"what happened in the last 2 minutes with lunch",
}

func newTracePipeline(t *testing.T, threshold int) (*Pipeline, *captureLLM) {
	t.Helper()
	cfg := db.DefaultMemoryConfig()
	cfg.FullScanThreshold = threshold
	memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	for _, f := range traceFacts() {
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	cap := newCaptureLLM("fixed answer")
	p, err := NewPipeline(memDB, cap)
	if err != nil {
		t.Fatal(err)
	}
	return p, cap
}

// Turning the trace on changes neither the facts Ask puts in the prompt nor
// the prompt itself, on the full-scan path and the indexed path, and the
// trace agrees with what Ask did.
func TestAskTraceDoesNotChangeResult(t *testing.T) {
	noSecrets := func(f types.Fact) bool { return !strings.HasPrefix(f.Content, "secret:") }
	variants := []struct {
		name     string
		maxFacts int
		explicit bool
		filter   FactFilter
		meta     types.MetaFilter
		env      string
	}{
		{name: "type budget"},
		{name: "explicit 3", maxFacts: 3, explicit: true, filter: noSecrets},
		{name: "meta", meta: types.MetaFilter{"kind": {"fix"}}},
		{name: "env override", maxFacts: 3, explicit: true, env: "5"},
	}
	for _, path := range []struct {
		name      string
		threshold int
	}{{"full scan", 10000}, {"indexed", 2}} {
		t.Run(path.name, func(t *testing.T) {
			p, cap := newTracePipeline(t, path.threshold)
			for _, v := range variants {
				t.Run(v.name, func(t *testing.T) {
					t.Setenv(envMaxFactsOverride, v.env)
					for _, q := range askTraceQuestions {
						opts := AskOptions{Now: traceNow, MaxFactsExplicit: v.explicit, Asker: []string{"alice"}, Meta: v.meta, SkipTrimWarning: true}
						off, err := p.Ask(q, v.maxFacts, v.filter, opts)
						if err != nil {
							t.Fatalf("%q: Ask off: %v", q, err)
						}
						offPrompt := cap.lastPrompt
						opts.Trace = &AskTrace{}
						on, err := p.Ask(q, v.maxFacts, v.filter, opts)
						if err != nil {
							t.Fatalf("%q: Ask on: %v", q, err)
						}
						if !slices.Equal(off.FactIDs, on.FactIDs) {
							t.Fatalf("%q: trace changed the facts:\noff %v\non  %v", q, off.FactIDs, on.FactIDs)
						}
						if offPrompt != cap.lastPrompt {
							t.Fatalf("%q: trace changed the prompt", q)
						}
						checkAskTrace(t, p, q, v.maxFacts, v.explicit, v.env, opts.Trace, on)

						a, err := json.Marshal(opts.Trace)
						if err != nil {
							t.Fatalf("%q: marshal: %v", q, err)
						}
						opts.Trace = &AskTrace{}
						if _, err := p.Ask(q, v.maxFacts, v.filter, opts); err != nil {
							t.Fatal(err)
						}
						b, _ := json.Marshal(opts.Trace)
						if string(a) != string(b) {
							t.Errorf("%q: trace not deterministic:\n%s\n%s", q, a, b)
						}
					}
				})
			}
		})
	}
}

func checkAskTrace(t *testing.T, p *Pipeline, q string, maxFacts int, explicit bool, env string, tr *AskTrace, res Result) {
	t.Helper()
	if !slices.Equal(tr.FactIDs, res.FactIDs) {
		t.Errorf("%q: trace FactIDs %v, result %v", q, tr.FactIDs, res.FactIDs)
	}
	if tr.QuestionType != res.QuestionType || tr.Classify.Type != res.QuestionType {
		t.Errorf("%q: trace type %q/%q, result %q", q, tr.QuestionType, tr.Classify.Type, res.QuestionType)
	}
	wantSource := "type"
	switch {
	case env != "":
		wantSource = "env"
	case explicit && maxFacts > 0:
		wantSource = "caller"
	}
	if tr.BudgetSource != wantSource || tr.ResolvedBudget != p.routeMaxFacts(res.QuestionType, maxFacts, explicit, sizeLimitFromEnv()) {
		t.Errorf("%q: budget %d from %q, want %q", q, tr.ResolvedBudget, tr.BudgetSource, wantSource)
	}

	// The recall Ask used is the last one; its returned facts, less the
	// keep check's drops, are the ranked facts (before a self-question's
	// asker sample goes in front).
	if len(tr.Recalls) == 0 || len(tr.Recalls) > 2 {
		t.Fatalf("%q: %d recalls", q, len(tr.Recalls))
	}
	windowed := !tr.TimeFilter.Since.IsZero() || !tr.TimeFilter.Before.IsZero()
	if windowed != (tr.Recalls[0].Label == "windowed") {
		t.Errorf("%q: window %v but first recall %q", q, windowed, tr.Recalls[0].Label)
	}
	used := tr.Recalls[len(tr.Recalls)-1]
	if len(tr.Recalls) == 2 || !windowed {
		if used.Label != "unfiltered" || tr.FallbackReason == "" {
			t.Errorf("%q: fallback recall %q, reason %q", q, used.Label, tr.FallbackReason)
		}
	} else if tr.FallbackReason != "" {
		t.Errorf("%q: no fallback but reason %q", q, tr.FallbackReason)
	}
	if len(used.Trace.Returned) != used.Facts {
		t.Errorf("%q: recall returned %d facts, trace %d", q, used.Facts, len(used.Trace.Returned))
	}
	dropped := map[types.FactID]bool{}
	for _, d := range tr.Drops {
		if d.Stage == "recall" {
			dropped[d.ID] = true
		}
	}
	var kept []string
	for _, id := range used.Trace.Returned {
		if !dropped[id] {
			kept = append(kept, string(id))
		}
	}
	if tr.Self == nil {
		if len(tr.ContextDropped) == 0 && !slices.Equal(kept, res.FactIDs) {
			t.Errorf("%q: recall less drops %v, prompt %v", q, kept, res.FactIDs)
		}
	} else {
		// Asker sample first, then the ranked facts, deduplicated.
		var want []string
		seen := map[string]bool{}
		for _, id := range tr.Self.SampleIDs {
			want = append(want, string(id))
			seen[string(id)] = true
		}
		for _, id := range kept {
			if !seen[id] {
				want = append(want, id)
			}
		}
		want = want[:min(len(want), tr.ResolvedBudget)]
		if !slices.Equal(want, res.FactIDs) {
			t.Errorf("%q: sample+recall %v, prompt %v", q, want, res.FactIDs)
		}
	}
}

// Specific records: the prompt echo is dropped as one, the caller filter's
// rejections are named, and a window that finds nothing falls back.
func TestAskTraceRecords(t *testing.T) {
	p, _ := newTracePipeline(t, 10000)
	noSecrets := func(f types.Fact) bool { return !strings.HasPrefix(f.Content, "secret:") }

	tr := &AskTrace{}
	if _, err := p.Ask("how did the parquet rollout go?", 0, noSecrets, AskOptions{Now: traceNow, Trace: tr}); err != nil {
		t.Fatal(err)
	}
	reasons := map[types.FactID]string{}
	for _, d := range tr.Drops {
		reasons[d.ID] = d.Reason
	}
	if reasons["echo"] != "prompt echo" || reasons["h-2"] != "caller filter" {
		t.Errorf("drops %+v, want echo as prompt echo and h-2 as caller filter", tr.Drops)
	}
	if tr.FallbackReason != "no window" || tr.Recalls[0].Trace.Keyword.Match != `"parquet" OR "rollout" OR "go"` {
		t.Errorf("fallback %q, match %q", tr.FallbackReason, tr.Recalls[0].Trace.Keyword.Match)
	}

	tr = &AskTrace{}
	if _, err := p.Ask("lunch in the last 2 minutes", 0, nil, AskOptions{Now: traceNow, Trace: tr}); err != nil {
		t.Fatal(err)
	}
	if tr.TimeFilter.Matched != "in the last 2 minutes" || len(tr.Recalls) != 2 || tr.FallbackReason != "windowed returned 0" {
		t.Errorf("time filter %+v, %d recalls, fallback %q", tr.TimeFilter, len(tr.Recalls), tr.FallbackReason)
	}

	tr = &AskTrace{}
	if _, err := p.Ask("what do you know about me in the last 2 minutes?", 0, nil, AskOptions{Now: traceNow, Asker: []string{"alice"}, Trace: tr}); err != nil {
		t.Fatal(err)
	}
	if tr.Self == nil || !tr.Self.WindowFellBack || len(tr.Self.SampleIDs) == 0 {
		t.Errorf("self trace %+v, want a sample drawn after the window fell back", tr.Self)
	}
}

// The trace names the facts fitContextBudget dropped and excerpted, and
// their counts match the result's.
func TestAskTraceContextTrim(t *testing.T) {
	// A large output limit shrinks the fact budget to about 2,100 tokens.
	t.Setenv("SHMEM_QA_MAX_TOKENS", "149948")
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := range 6 {
		facts = append(facts, types.Fact{
			ID:        types.FactID(fmt.Sprint(i + 1)),
			Content:   strings.Repeat(fmt.Sprintf("the deploy pipeline step %d runs checks. ", i), 90*(i%2+1)),
			Source:    types.SourceLLM,
			Timestamp: ts.Add(time.Duration(i) * time.Minute),
			Metadata:  map[string]string{},
		})
	}
	p, _ := newTestPipeline(t, facts, "the pipeline runs checks")
	opts := AskOptions{MaxFactsExplicit: true, SkipTrimWarning: true}
	off, err := p.Ask("what does the deploy pipeline run?", 10, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Trace = &AskTrace{}
	on, err := p.Ask("what does the deploy pipeline run?", 10, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	tr := opts.Trace
	if !slices.Equal(off.FactIDs, on.FactIDs) {
		t.Fatalf("trace changed the facts: %v vs %v", off.FactIDs, on.FactIDs)
	}
	if on.FactsDropped == 0 || on.FactsExcerpted == 0 {
		t.Fatalf("dropped %d, excerpted %d; the test's facts no longer trigger both", on.FactsDropped, on.FactsExcerpted)
	}
	if len(tr.ContextDropped) != on.FactsDropped || len(tr.ContextExcerpted) != on.FactsExcerpted {
		t.Errorf("trace dropped %v excerpted %v; result %d, %d", tr.ContextDropped, tr.ContextExcerpted, on.FactsDropped, on.FactsExcerpted)
	}
	for _, id := range tr.ContextDropped {
		if slices.Contains(on.FactIDs, string(id)) {
			t.Errorf("dropped fact %s is in the prompt", id)
		}
	}
	for _, id := range tr.ContextExcerpted {
		if !slices.Contains(on.FactIDs, string(id)) {
			t.Errorf("excerpted fact %s is not in the prompt", id)
		}
	}
}

// Experiment.FactTokenCap cuts long facts to a smaller share of the
// context, so more of them fit; the trace's ContextFacts are the facts
// sent, excerpts as cut.
func TestAskFactTokenCap(t *testing.T) {
	// A large output limit shrinks the fact budget to about 2,100 tokens.
	t.Setenv("SHMEM_QA_MAX_TOKENS", "149948")
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := range 6 {
		facts = append(facts, types.Fact{
			ID:        types.FactID(fmt.Sprint(i + 1)),
			Content:   strings.Repeat(fmt.Sprintf("the deploy pipeline step %d runs checks. ", i), 90*(i%2+1)),
			Source:    types.SourceLLM,
			Timestamp: ts.Add(time.Duration(i) * time.Minute),
			Metadata:  map[string]string{},
		})
	}
	p, _ := newTestPipeline(t, facts, "the pipeline runs checks")
	ask := func(exp *Experiment) (Result, *AskTrace) {
		tr := &AskTrace{}
		res, err := p.Ask("what does the deploy pipeline run?", 10, nil, AskOptions{MaxFactsExplicit: true, SkipTrimWarning: true, Trace: tr, Experiment: exp})
		if err != nil {
			t.Fatal(err)
		}
		return res, tr
	}
	off, offTr := ask(nil)
	on, onTr := ask(&Experiment{FactTokenCap: 300})
	if len(on.FactIDs) <= len(off.FactIDs) || on.FactsExcerpted <= off.FactsExcerpted {
		t.Fatalf("cap 300: %d facts, %d excerpted; off: %d, %d", len(on.FactIDs), on.FactsExcerpted, len(off.FactIDs), off.FactsExcerpted)
	}
	for _, c := range []struct {
		res Result
		tr  *AskTrace
		cap int
	}{{off, offTr, offTr.ContextBudget / 2}, {on, onTr, 300}} {
		if len(c.tr.ContextFacts) != len(c.res.FactIDs) {
			t.Fatalf("ContextFacts %d, prompt %d", len(c.tr.ContextFacts), len(c.res.FactIDs))
		}
		for i, f := range c.tr.ContextFacts {
			if string(f.ID) != c.res.FactIDs[i] {
				t.Errorf("ContextFacts[%d] = %s, prompt has %s", i, f.ID, c.res.FactIDs[i])
			}
			// An excerpt is whole passage windows, so it may run a window
			// (200 tokens) past the cap.
			if n := types.EstimateTokens(f.Content); n > c.cap+200 {
				t.Errorf("%s: %d tokens, over the cap %d", f.ID, n, c.cap)
			}
		}
	}
}
