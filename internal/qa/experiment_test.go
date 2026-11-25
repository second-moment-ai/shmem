package qa

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A nil Experiment, a zero one, and one that names every default give the
// same facts in the same order as Ask without the option, on the full-scan
// and indexed paths, with and without a trace.
func TestExperimentDefaultIsProduction(t *testing.T) {
	questions := append(append([]string{}, askTraceQuestions...), timeFilterTable...)
	questions = append(questions,
		"what did I fix today on parquet",
		"parquet work in the last week",
		"parquet work in the past week",
		"I just rolled back parquet",
	)
	defaults := []*Experiment{nil, {}, {TimeFilter: "default"}}
	for _, path := range []struct {
		name      string
		threshold int
	}{{"full scan", 10000}, {"indexed", 2}} {
		t.Run(path.name, func(t *testing.T) {
			p, _ := newTracePipeline(t, path.threshold)
			for _, q := range questions {
				for _, budget := range []int{0, 3} {
					base := AskOptions{Now: traceNow, MaxFactsExplicit: budget > 0, Asker: []string{"alice"}, SkipTrimWarning: true}
					want, err := p.Ask(q, budget, nil, base)
					if err != nil {
						t.Fatalf("%q: %v", q, err)
					}
					for _, e := range defaults {
						for _, traced := range []bool{false, true} {
							opts := base
							opts.Experiment = e
							if traced {
								opts.Trace = &AskTrace{}
							}
							got, err := p.Ask(q, budget, nil, opts)
							if err != nil {
								t.Fatalf("%q: %v", q, err)
							}
							if !slices.Equal(got.FactIDs, want.FactIDs) {
								t.Fatalf("%q budget %d experiment %+v: facts differ\nwant %v\ngot  %v", q, budget, e, want.FactIDs, got.FactIDs)
							}
						}
					}
				}
			}
		})
	}
}

func TestNarrowTimePatterns(t *testing.T) {
	now := traceNow
	day := 24 * time.Hour
	cases := []struct {
		q             string
		since, before time.Duration // 0 = unbounded
		none          bool
	}{
		{q: "what did I do today", none: true},
		{q: "what did I do recently", none: true},
		{q: "I just finished", none: true},
		{q: "what was that just now", none: true},
		{q: "what happened in the last week", since: 7 * day},
		{q: "what happened in the past week", since: 7 * day},
		{q: "what happened last week", since: 14 * day, before: 7 * day},
		{q: "the past week", since: 7 * day},
		{q: "this week's progress", since: 7 * day},
		{q: "what happened yesterday", since: 2 * day, before: day},
		{q: "yesterday and in the last week", since: 2 * day, before: day},
		{q: "last 2 days of work", since: 2 * day},
		{q: "what did I do in the past hour", since: time.Hour},
		{q: "10 minutes ago", since: 15 * time.Minute, before: 5 * time.Minute},
		{q: "this month", since: 30 * day},
	}
	for _, c := range cases {
		got := extractTimeFilterWith(relTimePatternsNarrow, c.q, now)
		var want db.RecallOptions
		if !c.none {
			want.Since = now.Add(-c.since)
			if c.before > 0 {
				want.Before = now.Add(-c.before)
			}
		}
		if !got.Since.Equal(want.Since) || !got.Before.Equal(want.Before) {
			t.Errorf("narrow %q = [%v, %v), want [%v, %v)", c.q, got.Since, got.Before, want.Since, want.Before)
		}
		tf := explainTimeFilterWith(relTimePatternsNarrow, c.q, now)
		if !tf.Since.Equal(got.Since) || !tf.Before.Equal(got.Before) {
			t.Errorf("narrow explain %q disagrees with extract", c.q)
		}
	}
	// The legacy table is the default with today and recently added back
	// and "in the last week" taken out, in the pre-v0.3.34 order.
	legacy := []struct {
		q             string
		since, before time.Duration
	}{
		{q: "what did I do today", since: day},
		{q: "what did I do recently", since: time.Hour},
		{q: "I just finished", since: time.Hour},
		{q: "what happened in the last week", since: 14 * day, before: 7 * day},
		{q: "what happened in the past week", since: 7 * day},
		{q: "what happened yesterday", since: 2 * day, before: day},
		{q: "10 minutes ago", since: 15 * time.Minute, before: 5 * time.Minute},
	}
	for _, c := range legacy {
		got := extractTimeFilterWith(relTimePatternsLegacy, c.q, now)
		want := db.RecallOptions{Since: now.Add(-c.since)}
		if c.before > 0 {
			want.Before = now.Add(-c.before)
		}
		if !got.Since.Equal(want.Since) || !got.Before.Equal(want.Before) {
			t.Errorf("legacy %q = [%v, %v), want [%v, %v)", c.q, got.Since, got.Before, want.Since, want.Before)
		}
	}
	if got, want := len(relTimePatternsLegacy), len(relTimePatterns)+1; got != want {
		t.Errorf("legacy table has %d patterns, want %d", got, want)
	}
}

// sessionPipeline holds two sessions of five turns each, interleaved in
// time so the time order and the session order disagree.
func sessionPipeline(t *testing.T) *Pipeline {
	t.Helper()
	cfg := db.DefaultMemoryConfig()
	memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	base := traceNow.Add(-10 * 24 * time.Hour)
	for ti := range 5 {
		for si, s := range []string{"a", "b"} {
			content := fmt.Sprintf("session %s turn %d filler", s, ti)
			if s == "a" && ti == 2 {
				content = "the shed paint colour we chose was green"
			}
			f := types.Fact{
				ID:        types.FactID(fmt.Sprintf("%s%d", s, ti)),
				Content:   content,
				Source:    types.SourceUser,
				Timestamp: base.Add(time.Duration(ti*2+si) * time.Minute),
				Metadata:  map[string]string{"session_id": s, "turn_idx": fmt.Sprint(ti)},
			}
			if _, err := memDB.InsertFact(f); err != nil {
				t.Fatal(err)
			}
		}
	}
	p, err := NewPipeline(memDB, newCaptureLLM("x"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExperimentNeighbours(t *testing.T) {
	p := sessionPipeline(t)
	q := "what colour did we paint the shed"
	ask := func(e *Experiment) []string {
		r, err := p.Ask(q+"?", 4, nil, AskOptions{Now: traceNow, MaxFactsExplicit: true, Experiment: e})
		if err != nil {
			t.Fatal(err)
		}
		return r.FactIDs
	}
	base := ask(nil)
	// Only a2 matches; the floor pads the rest in fact-id order.
	if !slices.Equal(base, []string{"a2", "a0", "a1", "a3"}) {
		t.Fatalf("base = %v", base)
	}
	// Time order around a2 is b1, a2, b2: both go behind a2, and the cut
	// back to 4 drops a1 and a3.
	if got := ask(&Experiment{Neighbours: "time", NeighbourTop: 1}); !slices.Equal(got, []string{"a2", "b1", "b2", "a0"}) {
		t.Errorf("time neighbours = %v", got)
	}
	// Session order around a2 is a1, a3, both already listed: nothing moves.
	if got := ask(&Experiment{Neighbours: "session", NeighbourTop: 1}); !slices.Equal(got, base) {
		t.Errorf("session neighbours = %v", got)
	}
	// Span 2 adds a4 (a0, a1, a3 are listed); with two anchors, a0's
	// session neighbour a1 is listed and b-turns are not its session.
	if got := ask(&Experiment{Neighbours: "session", NeighbourTop: 2, NeighbourSpan: 2}); !slices.Equal(got, []string{"a2", "a4", "a0", "a1"}) {
		t.Errorf("session span 2 = %v", got)
	}
	if got := ask(&Experiment{Neighbours: "time", NeighbourTop: 2}); !slices.Equal(got, []string{"a2", "b1", "b2", "a0"}) {
		t.Errorf("time top 2 = %v", got)
	}

	// SessionTurns, a map built from the store's facts, gives what the
	// metadata scan gives.
	all, err := p.DB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	byTurn := map[string][]types.FactID{}
	for _, f := range all {
		k := f.Metadata["session_id"] + "/" + f.Metadata["turn_idx"]
		byTurn[k] = append(byTurn[k], f.ID)
	}
	lookups := 0
	lookup := func(sid string, turn int) []types.FactID {
		lookups++
		return byTurn[sid+"/"+strconv.Itoa(turn)]
	}
	for _, e := range []Experiment{
		{Neighbours: "session", NeighbourTop: 1},
		{Neighbours: "session", NeighbourTop: 2, NeighbourSpan: 2},
		{Neighbours: "session", NeighbourTop: 4, NeighbourSpan: 3},
	} {
		scan := ask(&e)
		e.SessionTurns = lookup
		if got := ask(&e); !slices.Equal(got, scan) {
			t.Errorf("%+v: lookup %v, scan %v", e, got, scan)
		}
	}
	if lookups == 0 {
		t.Error("SessionTurns was never called")
	}
}

func TestExperimentWindowBackfill(t *testing.T) {
	p, _ := newTracePipeline(t, 10000)
	// "yesterday" holds two facts (y-1, y-2); the full-scan store pads the
	// windowed recall with every in-window fact, so it returns two.
	q := "what happened with parquet yesterday"
	plain, err := p.Ask(q, 0, nil, AskOptions{Now: traceNow})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.FactIDs) != 2 {
		t.Fatalf("windowed = %v, want 2 facts", plain.FactIDs)
	}
	tr := &AskTrace{}
	got, err := p.Ask(q, 5, nil, AskOptions{Now: traceNow, MaxFactsExplicit: true, Trace: tr, Experiment: &Experiment{WindowMinFacts: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.FactIDs) != 5 || !slices.Equal(sortedCopy(got.FactIDs[:2]), sortedCopy(plain.FactIDs)) {
		t.Errorf("backfilled = %v, want the 2 windowed first then 3 more", got.FactIDs)
	}
	if tr.WindowBackfill == nil || tr.WindowBackfill.WindowedKept != 2 || tr.WindowBackfill.Returned != 5 {
		t.Errorf("trace backfill = %+v", tr.WindowBackfill)
	}
	if n := len(tr.Recalls); n != 2 || tr.Recalls[1].Label != "backfill" {
		t.Errorf("recalls = %+v", tr.Recalls)
	}
	// At or above the minimum, nothing changes.
	same, _ := p.Ask(q, 0, nil, AskOptions{Now: traceNow, Experiment: &Experiment{WindowMinFacts: 2}})
	if !slices.Equal(same.FactIDs, plain.FactIDs) {
		t.Errorf("min 2 changed the result: %v", same.FactIDs)
	}
	// Off drops the window.
	off, _ := p.Ask(q, 0, nil, AskOptions{Now: traceNow, Experiment: &Experiment{TimeFilter: "off"}})
	if len(off.FactIDs) <= 2 || !strings.Contains(strings.Join(off.FactIDs, ","), "old-") {
		t.Errorf("time filter off = %v", off.FactIDs)
	}
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

// The recall fields reach every Recall Ask makes.
func TestExperimentRecallFields(t *testing.T) {
	p, _ := newTracePipeline(t, 2)
	q := "what did I fix yesterday on parquet since then"
	ask := func(e *Experiment) *db.RecallTrace {
		tr := &AskTrace{}
		if _, err := p.Ask(q, 0, nil, AskOptions{Now: traceNow, SkipTrimWarning: true, Trace: tr, Experiment: e}); err != nil {
			t.Fatal(err)
		}
		if len(tr.Recalls) == 0 {
			t.Fatal("no recall")
		}
		return tr.Recalls[len(tr.Recalls)-1].Trace
	}
	if (&Experiment{TimeFilter: "narrow", NeighbourTop: 3}).recall() != nil {
		t.Fatal("recall() should be nil without recall fields")
	}
	base := ask(nil)
	if base.FullScan || base.Recency == nil {
		t.Fatalf("baseline: full_scan %v recency %v", base.FullScan, base.Recency != nil)
	}
	got := ask(&Experiment{CandidateLimit: 777, NoRecency: true, DropTimeWords: true})
	if got.PerIndexLimit < 777 || got.Recency != nil {
		t.Fatalf("per_index %d recency %v", got.PerIndexLimit, got.Recency != nil)
	}
	if slices.Contains(got.Keyword.Tokens, "yesterday") || !slices.Contains(got.Keyword.DroppedTokens, "since") {
		t.Fatalf("tokens %v dropped %v", got.Keyword.Tokens, got.Keyword.DroppedTokens)
	}
	if got := ask(&Experiment{Fusion: "rrf"}); got.Combination != "rrf" {
		t.Fatalf("fusion: combination %q", got.Combination)
	}
	if (&Experiment{NoUserBoost: true}).recall() == nil {
		t.Fatal("recall() should carry NoUserBoost")
	}
	if rx := (&Experiment{WeightedPool: true}).recall(); rx == nil || !rx.WeightedPool {
		t.Fatal("recall() should carry WeightedPool")
	}
	if rx := (&Experiment{UserBoost: 1.25}).recall(); rx == nil || rx.UserBoost != 1.25 {
		t.Fatal("recall() should carry UserBoost")
	}
	if rx := (&Experiment{UserBoostNoToolStore: true}).recall(); rx == nil || !rx.UserBoostNoToolStore {
		t.Fatal("recall() should carry UserBoostNoToolStore")
	}
	if rx := (&Experiment{UserBoostProvenance: db.UserBoostPerson}).recall(); rx == nil || rx.UserBoostProvenance != db.UserBoostPerson {
		t.Fatal("recall() should carry UserBoostProvenance")
	}
	if got := ask(&Experiment{UserBoostNoToolStore: true}); got.StoreHasTool == nil || *got.StoreHasTool {
		t.Fatalf("no tool facts in the seed store: store_has_tool %v", got.StoreHasTool)
	}
	if rx := (&Experiment{FusionWeights: db.FusionWeightsLists}).recall(); rx == nil || rx.FusionWeights != db.FusionWeightsLists {
		t.Fatal("recall() should carry FusionWeights")
	}
	// Under rank fusion "lists" moves the down-weighting into the index
	// order, so none is applied to the fused score.
	if got := ask(&Experiment{Fusion: "rrf", FusionWeights: db.FusionWeightsLists}); got.Downweight != nil {
		t.Fatalf("lists: fused-score down-weighting %+v", got.Downweight)
	}
}

func TestExperimentUserBoostTypes(t *testing.T) {
	if _, err := ParseQuestionTypes("self,nope"); err == nil {
		t.Fatal("ParseQuestionTypes should reject an unknown type")
	}
	if _, err := ParseQuestionTypes(""); err == nil {
		t.Fatal("ParseQuestionTypes should reject an empty list")
	}
	ruleA, err := ParseQuestionTypes(" self , preference,self")
	if err != nil || !slices.Equal(ruleA, []QuestionType{QuestionSelf, QuestionPreference}) {
		t.Fatalf("parse: %v %v", ruleA, err)
	}
	e := &Experiment{UserBoostTypes: ruleA}
	for _, qt := range embedRouterTypes {
		rx := e.recallForTarget(targetForType(classifierRegex, qt), time.Time{})
		keep := qt == QuestionSelf || qt == QuestionPreference
		if keep && rx != nil {
			t.Fatalf("%s: listed type should keep production recall, got %+v", qt, rx)
		}
		if !keep && (rx == nil || !rx.NoUserBoost) {
			t.Fatalf("%s: unlisted type should have no user boost, got %+v", qt, rx)
		}
	}
	// A listed type keeps a non-default UserBoost; nil keeps the boost.
	if rx := (&Experiment{UserBoost: 1.25, UserBoostTypes: ruleA}).recallForTarget(targetForType(classifierRegex, QuestionSelf), time.Time{}); rx == nil || rx.NoUserBoost || rx.UserBoost != 1.25 {
		t.Fatalf("listed type with UserBoost: %+v", rx)
	}
	if (&Experiment{}).recallForTarget(targetForType(classifierRegex, QuestionDefault), time.Time{}) != nil {
		t.Fatal("nil UserBoostTypes should be production")
	}

	// End to end: the question's routed type decides the keyword scores.
	p, _ := newTracePipeline(t, 2)
	q := "what did I fix yesterday on parquet since then"
	qt := DefaultRouter.Route(q).RetrievalType
	var others []QuestionType
	for _, x := range embedRouterTypes {
		if x != qt {
			others = append(others, x)
		}
	}
	hits := func(e *Experiment) []db.KeywordTraceHit {
		tr := &AskTrace{}
		if _, err := p.Ask(q, 0, nil, AskOptions{Now: traceNow, SkipTrimWarning: true, Trace: tr, Experiment: e}); err != nil {
			t.Fatal(err)
		}
		return tr.Recalls[len(tr.Recalls)-1].Trace.Keyword.Hits
	}
	same := func(a, b []db.KeywordTraceHit) bool {
		return slices.EqualFunc(a, b, func(x, y db.KeywordTraceHit) bool { return x.ID == y.ID && x.Score == y.Score })
	}
	base, off := hits(nil), hits(&Experiment{NoUserBoost: true})
	if same(base, off) {
		t.Fatal("seed store has no user-boosted keyword hit for the question")
	}
	if !same(hits(&Experiment{UserBoostTypes: []QuestionType{qt}}), base) {
		t.Fatalf("type %s listed: scores should match production", qt)
	}
	if !same(hits(&Experiment{UserBoostTypes: others}), off) {
		t.Fatalf("type %s not listed: scores should match no user boost", qt)
	}
}

func TestExperimentAblate(t *testing.T) {
	var e Experiment
	if err := e.Ablate("tool-demotion, nope"); err == nil || e.NoToolDemotion {
		t.Fatalf("unknown name: err %v, changed %v", err, e.NoToolDemotion)
	}
	if err := e.Ablate("tool-demotion,echo-demotion,expansion,floor-pad,type-budgets,recency,time-filter,full-scan"); err != nil {
		t.Fatal(err)
	}
	want := Experiment{NoToolDemotion: true, NoEchoDemotion: true, NoTemporalExpansion: true, NoFloorPad: true,
		OneBudget: true, NoRecency: true, TimeFilter: "off", CappedPath: true}
	if !reflect.DeepEqual(e, want) {
		t.Fatalf("Ablate: %+v", e)
	}
	rx := e.recall()
	if rx == nil || !rx.NoTemporalExpansion || !rx.NoFloorPad || !rx.NoRecency || !rx.CappedPath {
		t.Fatalf("recall(): %+v", rx)
	}
}

func TestExperimentDownweightAndBudget(t *testing.T) {
	tool := types.Fact{Source: types.SourceTool, Content: "[Bash] ls"}
	echo := types.Fact{Source: types.SourceUser, Content: "based on our conversation history, yes"}
	plain := types.Fact{Source: types.SourceUser, Content: "we chose parquet"}
	weights := func(e *Experiment, qt QuestionType) []float64 {
		dw := e.downweight(qt)
		if dw == nil {
			return nil
		}
		return []float64{dw(tool), dw(echo), dw(plain)}
	}
	cases := []struct {
		e    *Experiment
		qt   QuestionType
		want []float64
	}{
		{nil, QuestionDefault, []float64{0.25, 0.1, 1}},
		{nil, QuestionTemporal, []float64{1, 0.1, 1}},
		{&Experiment{NoToolDemotion: true}, QuestionDefault, []float64{1, 0.1, 1}},
		{&Experiment{NoEchoDemotion: true}, QuestionDefault, []float64{0.25, 1, 1}},
		{&Experiment{NoToolDemotion: true, NoEchoDemotion: true}, QuestionDefault, nil},
		{&Experiment{ToolFactor: 0.55}, QuestionDefault, []float64{0.55, 0.1, 1}},
		{&Experiment{ToolFactor: 0.55}, QuestionTemporal, []float64{1, 0.1, 1}},
		{&Experiment{ToolFactor: 0.55, NoToolDemotion: true}, QuestionDefault, []float64{1, 0.1, 1}},
		{&Experiment{ToolFactor: 0.55, NoEchoDemotion: true}, QuestionDefault, []float64{0.55, 1, 1}},
	}
	for i, c := range cases {
		if got := weights(c.e, c.qt); !slices.Equal(got, c.want) {
			t.Errorf("case %d: weights %v, want %v", i, got, c.want)
		}
	}
	for _, qt := range []QuestionType{QuestionTemporal, QuestionKnowledgeUpdate, QuestionSelf} {
		if got := (*Experiment)(nil).budgetType(qt); got != qt {
			t.Errorf("nil: budget type %s for %s", got, qt)
		}
		if got := budgetForQuestionType((&Experiment{OneBudget: true}).budgetType(qt)); got != maxFactsSynthesis {
			t.Errorf("one budget: %d for %s", got, qt)
		}
	}
}

// FactTokenCap lowers the per-fact share of the context budget, never
// raises it above half the budget; unset it is half the budget.
func TestExperimentPerFactTokens(t *testing.T) {
	cases := []struct {
		e      *Experiment
		budget int
		want   int
	}{
		{nil, 1000, 500},
		{&Experiment{}, 1000, 500},
		{&Experiment{FactTokenCap: 200}, 1000, 200},
		{&Experiment{FactTokenCap: 800}, 1000, 500},
	}
	for i, c := range cases {
		if got := c.e.perFactTokens(c.budget); got != c.want {
			t.Errorf("case %d: %d, want %d", i, got, c.want)
		}
	}
}

// ContextBudget lowers the reader's context budget, never raises it; the
// per-fact share follows the lowered budget.
func TestExperimentContextBudget(t *testing.T) {
	cases := []struct {
		e      *Experiment
		budget int
		want   int
	}{
		{nil, 148000, 148000},
		{&Experiment{}, 148000, 148000},
		{&Experiment{ContextBudget: 58000}, 148000, 58000},
		{&Experiment{ContextBudget: 200000}, 148000, 148000},
	}
	for i, c := range cases {
		if got := c.e.contextBudget(c.budget); got != c.want {
			t.Errorf("case %d: %d, want %d", i, got, c.want)
		}
	}
	e := &Experiment{ContextBudget: 58000}
	if got := e.perFactTokens(e.contextBudget(148000)); got != 29000 {
		t.Errorf("per-fact share under a 58000 budget: %d, want 29000", got)
	}
}

// FrontIDs moves the named facts ahead of the rest, keeping each group's
// order; without it the list is unchanged.
func TestExperimentFrontFirst(t *testing.T) {
	facts := []types.Fact{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}
	ids := func(fs []types.Fact) string {
		var s string
		for _, f := range fs {
			s += string(f.ID)
		}
		return s
	}
	if got := ids((*Experiment)(nil).frontFirst(facts)); got != "abcd" {
		t.Errorf("nil experiment: %s", got)
	}
	if got := ids((&Experiment{}).frontFirst(facts)); got != "abcd" {
		t.Errorf("zero experiment: %s", got)
	}
	e := &Experiment{FrontIDs: []types.FactID{"d", "b", "x"}}
	if got := ids(e.frontFirst(facts)); got != "bdac" {
		t.Errorf("front b, d: %s, want bdac", got)
	}
}
