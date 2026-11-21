package db

import (
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A zero RecallExperiment is production: same facts, same order, on every
// path and option variant.
func TestRecallExperimentZeroIsProduction(t *testing.T) {
	for _, dc := range traceDBCases() {
		t.Run(dc.name, func(t *testing.T) {
			memDB := dc.open(t)
			seedTraceStore(t, memDB)
			for _, ov := range traceOptionVariants() {
				for _, q := range traceQuestions {
					want, err := memDB.Recall(q, 7, 0, ov.opts)
					if err != nil {
						t.Fatal(err)
					}
					opts := ov.opts
					opts.Experiment = &RecallExperiment{}
					got, err := memDB.Recall(q, 7, 0, opts)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(factIDs(got.Facts), factIDs(want.Facts)) {
						t.Fatalf("%s %q: zero experiment changed the result", ov.name, q)
					}
				}
			}
		})
	}
}

func TestTimeWords(t *testing.T) {
	extra := []*regexp.Regexp{regexp.MustCompile(`(?i)\b(?:recently|just now|just)\b`)}
	cases := []struct {
		q    string
		want []string
	}{
		{"what did I fix yesterday on parquet", []string{"yesterday"}},
		{"When was the first time I went to Paris?", []string{"first", "time"}},
		{"my order arrived late", nil},
		{"What order did I visit them in? I changed the order", []string{"what"}},
		{"what have I read since March", []string{"since"}},
		{"how long ago did I move", []string{"ago", "how", "long"}},
		{"what did I buy recently", []string{"recently"}},
	}
	for _, c := range cases {
		got := timeWords(c.q, append(append([]*regexp.Regexp{}, temporalPatterns...), extra...))
		var words []string
		for w := range got {
			words = append(words, w)
		}
		slices.Sort(words)
		if !slices.Equal(words, c.want) {
			t.Errorf("timeWords(%q) = %v, want %v", c.q, words, c.want)
		}
	}
}

func TestExperimentTokens(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	seedTraceStore(t, memDB)
	n, _ := memDB.Len()
	cases := []struct {
		q             string
		x             RecallExperiment
		kept, dropped []string
	}{
		// "parquet" is in 36 of 60 facts, "rollout" in 24, "lisbon" in 12.
		{"parquet rollout yesterday", RecallExperiment{DropTimeWords: true}, []string{"parquet", "rollout"}, []string{"yesterday"}},
		{"yesterday", RecallExperiment{DropTimeWords: true}, []string{"yesterday"}, nil},
		{"parquet rollout lisbon", RecallExperiment{DropCommonFraction: 0.5}, []string{"rollout", "lisbon"}, []string{"parquet"}},
		{"parquet rollout lisbon", RecallExperiment{DropCommonFraction: 0.3}, []string{"lisbon"}, []string{"parquet", "rollout"}},
		{"parquet rollout", RecallExperiment{DropCommonFraction: 0.3}, []string{"rollout"}, []string{"parquet"}},
		{"parquet since yesterday", RecallExperiment{DropTimeWords: true, DropCommonFraction: 0.3}, []string{"parquet"}, []string{"since", "yesterday"}},
		{"lisbon since yesterday", RecallExperiment{DropTimeWords: true, DropCommonFraction: 0.3}, []string{"lisbon"}, []string{"since", "yesterday"}},
	}
	for _, c := range cases {
		kept, dropped := memDB.experimentTokens(c.q, n, &c.x)
		if !slices.Equal(kept, c.kept) || !slices.Equal(dropped, c.dropped) {
			t.Errorf("%q %+v: kept %v dropped %v, want %v / %v", c.q, c.x, kept, dropped, c.kept, c.dropped)
		}
	}
}

// The path switches show up in the trace as asked.
func TestRecallExperimentPath(t *testing.T) {
	memDB := traceDBCases()[0].open(t) // full scan by size
	seedTraceStore(t, memDB)
	q := "what did I do recently with parquet since then"
	run := func(x *RecallExperiment, opts RecallOptions) *RecallTrace {
		tr := &RecallTrace{}
		opts.Trace, opts.Experiment = tr, x
		if _, err := memDB.Recall(q, 7, 0, opts); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	if tr := run(nil, RecallOptions{}); !tr.FullScan {
		t.Fatal("baseline should be full scan")
	}
	tr := run(&RecallExperiment{CappedPath: true}, RecallOptions{})
	if tr.FullScan || tr.PerIndexLimit != 14 || tr.Recency == nil {
		t.Fatalf("capped: full_scan %v per_index %d recency %v", tr.FullScan, tr.PerIndexLimit, tr.Recency != nil)
	}
	tr = run(&RecallExperiment{CappedPath: true, CandidateLimit: 30, NoRecency: true}, RecallOptions{})
	if tr.FullScan || tr.PerIndexLimit != 30 || tr.Recency != nil {
		t.Fatalf("capped+limit+no recency: full_scan %v per_index %d recency %v", tr.FullScan, tr.PerIndexLimit, tr.Recency != nil)
	}
	tr = run(&RecallExperiment{CappedPath: true, CandidateLimit: 30}, RecallOptions{Since: traceBase.Add(10 * time.Hour)})
	if tr.PerIndexLimit != windowCandidatePool {
		t.Fatalf("windowed limit %d, want %d", tr.PerIndexLimit, windowCandidatePool)
	}
	tr = run(&RecallExperiment{DropTimeWords: true}, RecallOptions{})
	if !slices.Equal(tr.Keyword.Tokens, []string{"recently", "parquet"}) || !slices.Equal(tr.Keyword.DroppedTokens, []string{"since"}) {
		t.Fatalf("tokens %v dropped %v", tr.Keyword.Tokens, tr.Keyword.DroppedTokens)
	}
}

func TestRecallExperimentScoring(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	seedTraceStore(t, memDB)
	q := "what did I do recently with parquet since then"
	run := func(x *RecallExperiment) *RecallTrace {
		tr := &RecallTrace{}
		if _, err := memDB.Recall(q, 7, 0, RecallOptions{Trace: tr, Experiment: x}); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	base := run(nil)
	if base.Combination != "max" {
		t.Fatalf("baseline combination %q", base.Combination)
	}
	off := run(&RecallExperiment{NoUserBoost: true})
	if len(off.Keyword.Hits) != len(base.Keyword.Hits) {
		t.Fatalf("hits %d vs %d", len(off.Keyword.Hits), len(base.Keyword.Hits))
	}
	boosted := 0
	for i, h := range base.Keyword.Hits {
		o := off.Keyword.Hits[i]
		if o.ID != h.ID {
			t.Fatalf("hit %d: order changed", i)
		}
		if o.UserBoosted != h.UserBoosted {
			t.Fatalf("hit %d: user flag changed", i)
		}
		want := h.Score
		if h.UserBoosted {
			boosted++
			want = h.Score / 2
		}
		if o.Score != want {
			t.Fatalf("hit %d: score %v, want %v", i, o.Score, want)
		}
	}
	if boosted == 0 {
		t.Fatal("seed store has no user-boosted hit for the query")
	}
	// UserBoost replaces the factor; NoUserBoost wins over it.
	mild := run(&RecallExperiment{UserBoost: 1.25})
	both := run(&RecallExperiment{UserBoost: 1.25, NoUserBoost: true})
	for i, h := range off.Keyword.Hits {
		want := h.Score
		if h.UserBoosted {
			want = h.Score * 1.25
		}
		if got := mild.Keyword.Hits[i].Score; got != want {
			t.Fatalf("hit %d: user boost 1.25 score %v, want %v", i, got, want)
		}
		if got := both.Keyword.Hits[i].Score; got != h.Score {
			t.Fatalf("hit %d: no user boost with 1.25 score %v, want %v", i, got, h.Score)
		}
	}
	if one := run(&RecallExperiment{UserBoost: 1}); !slices.EqualFunc(one.Keyword.Hits, off.Keyword.Hits, func(a, b KeywordTraceHit) bool { return a.ID == b.ID && a.Score == b.Score }) {
		t.Fatal("user boost 1 should score as no user boost")
	}
	if tr := run(&RecallExperiment{Fusion: "rrf"}); tr.Combination != "rrf" || tr.RRFK != defaultRRFK {
		t.Fatalf("rrf: combination %q k %d", tr.Combination, tr.RRFK)
	}
	if tr := run(&RecallExperiment{Fusion: "rrf", CappedPath: true}); tr.Combination != "rrf" || tr.Recency == nil {
		t.Fatalf("rrf capped: combination %q recency %v", tr.Combination, tr.Recency != nil)
	}
}

func TestRecallExperimentTemporalOverride(t *testing.T) {
	q := "what did I fix yesterday"
	if got := (*RecallExperiment)(nil).temporalHint(q); got != "yesterday" {
		t.Fatalf("nil experiment: hint %q, want the regex's", got)
	}
	if got := (&RecallExperiment{NoRecency: true}).temporalHint(q); got != "yesterday" {
		t.Fatalf("no override: hint %q", got)
	}
	if got := (&RecallExperiment{TemporalOverride: true}).temporalHint(q); got != "" {
		t.Fatalf("override off: hint %q", got)
	}
	if got := (&RecallExperiment{TemporalOverride: true, TemporalHint: "embed:temporal"}).temporalHint("what is my cat called"); got != "embed:temporal" {
		t.Fatalf("override on: hint %q", got)
	}
}

// UserBoostNoToolStore keeps the user boost while the store holds no tool
// output and drops it once it does, reading the store at every Recall.
func TestRecallExperimentUserBoostNoToolStore(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	seedTraceStore(t, memDB)
	q := "what did I do recently with parquet since then"
	run := func(x *RecallExperiment) *RecallTrace {
		tr := &RecallTrace{}
		if _, err := memDB.Recall(q, 7, 0, RecallOptions{Trace: tr, Experiment: x}); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	same := func(a, b *RecallTrace) bool {
		return slices.EqualFunc(a.Keyword.Hits, b.Keyword.Hits, func(x, y KeywordTraceHit) bool { return x.ID == y.ID && x.Score == y.Score })
	}
	rule := &RecallExperiment{UserBoostNoToolStore: true}
	hasTool := func(tr *RecallTrace) bool {
		if tr.StoreHasTool == nil {
			t.Fatal("rule on: the store was not probed")
		}
		return *tr.StoreHasTool
	}

	base, off := run(nil), run(&RecallExperiment{NoUserBoost: true})
	if same(base, off) {
		t.Fatal("seed store has no user-boosted keyword hit for the query")
	}
	if base.StoreHasTool != nil {
		t.Fatal("rule off: the store should not be probed")
	}
	got := run(rule)
	if hasTool(got) || !same(got, base) {
		t.Fatal("no tool facts: scores should match production")
	}

	id, err := memDB.InsertFact(types.Fact{Content: "go test ./... exit 0", Source: types.SourceTool, Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	base, off = run(nil), run(&RecallExperiment{NoUserBoost: true})
	got = run(rule)
	if !hasTool(got) || !same(got, off) || same(got, base) {
		t.Fatal("a tool fact: scores should match no user boost")
	}

	if ok, err := memDB.Delete(id); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if got := run(rule); hasTool(got) || !same(got, run(nil)) {
		t.Fatal("tool fact deleted: the boost should be back")
	}
}

// NoFloorPad leaves a full scan's unmatched facts out of the ranking, and
// NoTemporalExpansion leaves out the neighbours a temporal hint adds.
func TestRecallExperimentAblations(t *testing.T) {
	memDB := traceDBCases()[0].open(t) // full scan by size
	seedTraceStore(t, memDB)
	q := "what did I do yesterday with lisbon"
	run := func(x *RecallExperiment) (*RecallTrace, []types.FactID) {
		tr := &RecallTrace{}
		res, err := memDB.Recall(q, 50, 0, RecallOptions{Trace: tr, Experiment: x})
		if err != nil {
			t.Fatal(err)
		}
		return tr, factIDs(res.Facts)
	}
	base, baseIDs := run(nil)
	if !base.FullScan || base.FloorPadded == 0 || base.Expansion == nil {
		t.Fatalf("baseline: full_scan %v padded %d expansion %v", base.FullScan, base.FloorPadded, base.Expansion != nil)
	}
	tr, ids := run(&RecallExperiment{NoFloorPad: true})
	if tr.FloorPadded != 0 || len(ids) >= len(baseIDs) {
		t.Fatalf("no floor pad: padded %d, %d facts vs %d", tr.FloorPadded, len(ids), len(baseIDs))
	}
	if tr, _ := run(&RecallExperiment{NoTemporalExpansion: true}); tr.Expansion != nil || tr.TemporalHint == "" {
		t.Fatalf("no expansion: expansion %v hint %q", tr.Expansion != nil, tr.TemporalHint)
	}
}

func TestClassifyUserTurn(t *testing.T) {
	for _, c := range []struct {
		content string
		want    userTurnOrigin
	}{
		{"please rerun the parquet tests", originPerson},
		{"  <agent-message from=\"a1\">\nthe parquet run finished", originAgentMessage},
		{"<cross-session-message from=\"s1\">done</cross-session-message>", originAgentMessage},
		{"<task-notification>\n<status>completed</status>", originNotification},
		{"<side-sessions-event>a side session ended", originNotification},
		{"[Cross-session idle notice] the other session is idle", originNotification},
		{"<scheduled-task name=\"scan\">\nrun the scan", originHarness},
		{"<bash-input>ls</bash-input><bash-stdout>a</bash-stdout>", originHarness},
		// A wrapper around text the person typed, a tag that only shares a
		// prefix, and a tag that is not at the start all count as typed.
		{"[Artifact comment sent to Claude]\nthis line is wrong", originPerson},
		{"<agent-messages>not the wrapper", originPerson},
		{"see the <agent-message from=\"a1\"> above", originPerson},
		{"[user] <task-notification> quoted in a chat turn", originPerson},
	} {
		if got := classifyUserTurn(c.content); got != c.want {
			t.Errorf("%q: origin %d, want %d", c.content, got, c.want)
		}
	}
}

// UserBoostProvenance boosts user turns of one origin only, and stops the
// "[user]" content tag from boosting facts of other sources.
func TestRecallExperimentUserBoostProvenance(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	seedTraceStore(t, memDB)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ins := func(content string, src types.Source) types.FactID {
		id, err := memDB.InsertFact(types.Fact{Content: content, Source: src, Timestamp: at})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	agent := ins("<agent-message from=\"a1\">\nthe parquet reader is done</agent-message>", types.SourceUser)
	note := ins("<task-notification>\nparquet reader task completed</task-notification>", types.SourceUser)
	quoted := ins("[user] said the parquet reader is done", types.SourceLLM)

	q := "parquet reader"
	trace := func(x *RecallExperiment) *RecallTrace {
		tr := &RecallTrace{}
		if _, err := memDB.Recall(q, 7, 0, RecallOptions{Trace: tr, Experiment: x}); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	run := func(x *RecallExperiment) map[types.FactID]bool {
		out := map[types.FactID]bool{}
		for _, h := range trace(x).Keyword.Hits {
			out[h.ID] = h.UserBoosted
		}
		return out
	}
	base := run(nil)
	for _, id := range []types.FactID{agent, note, quoted} {
		if !base[id] {
			t.Fatalf("production: %s should be boosted", id)
		}
	}
	person := run(&RecallExperiment{UserBoostProvenance: UserBoostPerson})
	reverse := run(&RecallExperiment{UserBoostProvenance: UserBoostAgentMessage})
	typed := 0
	for id, boosted := range base {
		switch id {
		case agent:
			if person[id] || !reverse[id] {
				t.Fatal("agent message: boosted only under agent-message")
			}
		case note, quoted:
			if person[id] || reverse[id] {
				t.Fatalf("%s: boosted under a provenance mode", id)
			}
		default:
			if person[id] != boosted || reverse[id] {
				t.Fatalf("%s: typed turn should keep production's flag under person, none under agent-message", id)
			}
			if boosted {
				typed++
			}
		}
	}
	if typed == 0 {
		t.Fatal("seed store has no person-typed boosted hit for the query")
	}
	// NoUserBoost still wins.
	off := trace(&RecallExperiment{NoUserBoost: true}).Keyword.Hits
	both := trace(&RecallExperiment{UserBoostProvenance: UserBoostPerson, NoUserBoost: true}).Keyword.Hits
	if !slices.EqualFunc(off, both, func(a, b KeywordTraceHit) bool { return a.ID == b.ID && a.Score == b.Score }) {
		t.Fatal("NoUserBoost with a provenance mode should score as NoUserBoost")
	}
}
