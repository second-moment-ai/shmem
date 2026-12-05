package qa

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// embedHeldOut are hand-written questions, none of them an exemplar and
// none taken from a benchmark, with the type a reader would give them.
// They chose the router's model, centring, threshold and margin
// (TestEmbedRouterSweep) and pin its behaviour (TestEmbedRouterHeldOut).
var embedHeldOut = []struct {
	q    string
	want QuestionType
}{
	// self
	{"What's your picture of me so far?", QuestionSelf},
	{"Based on everything, who do you think I am?", QuestionSelf},
	{"Can you sum me up in a paragraph?", QuestionSelf},
	{"What info do you have on me personally?", QuestionSelf},
	{"What have you figured out about me over time?", QuestionSelf},
	{"Describe my life as you understand it.", QuestionSelf},
	{"What do you know about my personal life?", QuestionSelf},
	{"Tell me about myself.", QuestionSelf},
	// aggregative
	{"Which countries have I been to?", QuestionAggregative},
	{"How many cups of coffee do I drink a day on average across the week?", QuestionAggregative},
	{"What instruments can I play?", QuestionAggregative},
	{"Give me every vendor we've talked to about observability.", QuestionAggregative},
	{"How many siblings do I have?", QuestionAggregative},
	{"What are the side projects I've started?", QuestionAggregative},
	{"How many incidents did we have in October?", QuestionAggregative},
	{"Which podcasts have I listened to?", QuestionAggregative},
	{"Total up what I've spent on the car repairs.", QuestionAggregative},
	{"What courses have I taken online?", QuestionAggregative},
	// temporal
	{"When was my last dentist appointment?", QuestionTemporal},
	{"How long did the beta last?", QuestionTemporal},
	{"Which came first, my promotion or the move?", QuestionTemporal},
	{"What date is my sister's wedding?", QuestionTemporal},
	{"How many years have I lived in Berlin?", QuestionTemporal},
	{"When did we switch to the new CI provider?", QuestionTemporal},
	{"What was I working on the month before the reorg?", QuestionTemporal},
	{"How long ago did the outage happen?", QuestionTemporal},
	{"What did I do on my birthday last year?", QuestionTemporal},
	{"When did I first mention wanting to learn Spanish?", QuestionTemporal},
	// preference
	{"Got any ideas for a team-building activity we'd like?", QuestionPreference},
	{"What should I read next?", QuestionPreference},
	{"Which snacks do I like?", QuestionPreference},
	{"Could you suggest a hike near me that I'd like?", QuestionPreference},
	{"What's a good present for my dad, given what he likes?", QuestionPreference},
	{"What kind of vacation do I enjoy most?", QuestionPreference},
	{"Recommend a dessert for the dinner party.", QuestionPreference},
	{"What should I wear to the wedding?", QuestionPreference},
	// knowledge-update
	{"What's my address now that I've moved?", QuestionKnowledgeUpdate},
	{"Who is the current tech lead on search?", QuestionKnowledgeUpdate},
	{"Am I still taking the evening classes?", QuestionKnowledgeUpdate},
	{"What's the up-to-date deadline for the report?", QuestionKnowledgeUpdate},
	{"Which version of Go are we on now?", QuestionKnowledgeUpdate},
	{"What's my current personal best in the 5k?", QuestionKnowledgeUpdate},
	{"Is the office still in the same building?", QuestionKnowledgeUpdate},
	{"What's the latest on my visa application?", QuestionKnowledgeUpdate},
	// default
	{"What's the name of my landlord?", QuestionDefault},
	{"Which cloud region is production in?", QuestionDefault},
	{"What is my cat called?", QuestionDefault},
	{"Who recommended the accountant to me?", QuestionDefault},
	{"What did the reviewer object to in the auth PR?", QuestionDefault},
	{"What school do my kids go to?", QuestionDefault},
	{"Why did the migration script fail?", QuestionDefault},
	{"What model of bike do I ride?", QuestionDefault},
}

// embedHeldOutB is a second held-out table, written after the exemplars
// were rebalanced by topic (the first table had shown that content words
// drive the nearest exemplar) and before the router was run on it. The
// first table informed that rebalancing; this one did not inform
// anything, so it is the fairer check.
var embedHeldOutB = []struct {
	q    string
	want QuestionType
}{
	// self
	{"What's your understanding of who I am?", QuestionSelf},
	{"Give me a rundown of what you know about me.", QuestionSelf},
	{"How well do you know me? Tell me what you've got.", QuestionSelf},
	{"What would you say my main interests are, overall?", QuestionSelf},
	{"If you had to introduce me to someone, what would you say?", QuestionSelf},
	{"What's my story, as you have it?", QuestionSelf},
	// aggregative
	{"Which museums have I visited?", QuestionAggregative},
	{"How many meetings did I have with the design team?", QuestionAggregative},
	{"What are all the allergies I've mentioned?", QuestionAggregative},
	{"List the board games we own.", QuestionAggregative},
	{"How many runs did I log in March?", QuestionAggregative},
	{"Which frameworks have we tried for the mobile app?", QuestionAggregative},
	{"How much have I donated to charity overall?", QuestionAggregative},
	{"What countries has my brother lived in?", QuestionAggregative},
	// temporal
	{"When did I get my driver's license?", QuestionTemporal},
	{"How long has the bug been open?", QuestionTemporal},
	{"Was the team offsite before or after the launch?", QuestionTemporal},
	{"What day did I pick up the new glasses?", QuestionTemporal},
	{"How many days until my passport expires?", QuestionTemporal},
	{"What did I do last weekend?", QuestionTemporal},
	{"When did we last update the dependencies?", QuestionTemporal},
	{"How long did it take me to finish the thesis?", QuestionTemporal},
	// preference
	{"What board game would the family enjoy tonight?", QuestionPreference},
	{"Which running shoes would suit me?", QuestionPreference},
	{"Any thoughts on where I should go for my anniversary?", QuestionPreference},
	{"What kind of tea do I like best?", QuestionPreference},
	{"What should I get my coworker for her farewell?", QuestionPreference},
	{"Can you suggest a name for my new puppy?", QuestionPreference},
	{"What's a TV series I'd probably like?", QuestionPreference},
	// knowledge-update
	{"What team am I on now?", QuestionKnowledgeUpdate},
	{"Is the search service still running on the old cluster?", QuestionKnowledgeUpdate},
	{"What's my phone number these days?", QuestionKnowledgeUpdate},
	{"Do I still work from home on Fridays?", QuestionKnowledgeUpdate},
	{"What's the current price of our pro plan?", QuestionKnowledgeUpdate},
	{"Who is my doctor now after the switch?", QuestionKnowledgeUpdate},
	{"How many hours a week am I working at present?", QuestionKnowledgeUpdate},
	// default
	{"What is my neighbour's name?", QuestionDefault},
	{"Which library do we use for logging?", QuestionDefault},
	{"What did my mechanic say about the brakes?", QuestionDefault},
	{"Where is the spare key kept?", QuestionDefault},
	{"What size are my shoes?", QuestionDefault},
	{"Who approved the budget for the offsite?", QuestionDefault},
	{"What's the license plate of my car?", QuestionDefault},
	{"How does the retry logic in the uploader work?", QuestionDefault},
}

// potionModelCached reports whether the model's files are in the go-potion
// cache (the tests skip rather than download).
func potionModelCached(model string) bool {
	dir := os.Getenv("GO_POTION_HOME")
	if dir == "" {
		c, err := os.UserCacheDir()
		if err != nil {
			return false
		}
		dir = filepath.Join(c, "go-potion")
	}
	sub := map[string]string{"potion-base-8m": "BASE8M", "potion-base-32m": "BASE32M", "potion-base-4m": "BASE4M", "potion-base-2m": "BASE2M", "potion-retrieval-32m": "RETRIEVAL32M"}[model]
	for _, f := range []string{"model.safetensors", "tokenizer.json"} {
		if _, err := os.Stat(filepath.Join(dir, sub, f)); err != nil {
			return false
		}
	}
	return true
}

func requirePotion(t *testing.T, model string) {
	t.Helper()
	if !potionModelCached(model) {
		t.Skipf("%s not in the go-potion cache (set GO_POTION_HOME); skipping", model)
	}
}

// heldOutCase is one hand-written question and the type a reader would
// give it.
type heldOutCase = struct {
	q    string
	want QuestionType
}

// TestEmbedRouterSweep prints, for each model and centring, how the router
// does on each held-out table at a grid of thresholds and margins, next to
// the regex classifier. It chose the constants; run it with -v and
// EMBED_ROUTER_SWEEP=1. "right" counts a default question that abstains as
// right; "wrong" is a question routed to a non-default type it is not.
func TestEmbedRouterSweep(t *testing.T) {
	if os.Getenv("EMBED_ROUTER_SWEEP") == "" {
		t.Skip("set EMBED_ROUTER_SWEEP=1 to print the threshold sweep")
	}
	sets := []struct {
		name  string
		cases []heldOutCase
	}{{"A", embedHeldOut}, {"B", embedHeldOutB}}
	for _, set := range sets {
		right, wrong := 0, 0
		for _, h := range set.cases {
			got := ClassifyQuestion(h.q)
			if got == h.want {
				right++
			} else if got != QuestionDefault {
				wrong++
			}
		}
		t.Logf("regex on %s: right=%d wrong=%d of %d", set.name, right, wrong, len(set.cases))
	}
	for _, model := range []string{"potion-base-8m", "potion-base-32m", "potion-retrieval-32m"} {
		if !potionModelCached(model) {
			t.Logf("%s: not cached, skipped", model)
			continue
		}
		for _, center := range []bool{false, true} {
			c := newEmbedClassifier(model, -1, 0, center, potionEmbedder(model))
			var lines []string
			for _, set := range sets {
				type row struct {
					best, runner float64
					bt, want     QuestionType
				}
				var rows []row
				for _, h := range set.cases {
					_, tr, err := c.classify(h.q)
					if err != nil {
						t.Fatal(err)
					}
					rows = append(rows, row{tr.BestScore, tr.RunnerScore, tr.Best, h.want})
				}
				for _, th := range []float64{0, 0.2, 0.25, 0.3, 0.35, 0.4, 0.45, 0.5} {
					for _, mg := range []float64{0, 0.02, 0.03, 0.05, 0.08, 0.10, 0.12, 0.15} {
						right, wrong, abst := 0, 0, 0
						for _, r := range rows {
							got := r.bt
							if r.best < th || r.best-r.runner < mg {
								got = QuestionDefault
								abst++
							}
							if got == r.want {
								right++
							} else if got != QuestionDefault {
								wrong++
							}
						}
						lines = append(lines, fmt.Sprintf("%s set=%s th=%.2f mg=%.2f right=%d wrong=%d abstain=%d of %d", model, set.name, th, mg, right, wrong, abst, len(rows)))
					}
				}
			}
			t.Logf("center=%v\n%s", center, strings.Join(lines, "\n"))
		}
	}
}

// TestEmbedRouterHeldOut reports the shipped router on both held-out
// tables, per type, and guards against a large regression: on each table
// at most 15% of questions may go to a wrong non-default type (the chosen
// constants give 7 of 52 and 4 of 44) and at least 35% must be right
// (28 of 52 and 20 of 44).
func TestEmbedRouterHeldOut(t *testing.T) {
	requirePotion(t, EmbedRouterModel)
	for _, set := range []struct {
		name  string
		cases []heldOutCase
	}{{"A", embedHeldOut}, {"B", embedHeldOutB}} {
		right, wrong := 0, 0
		byType := map[QuestionType][2]int{}
		for _, h := range set.cases {
			got, tr, err := routerClassifier.classify(h.q)
			if err != nil {
				t.Fatal(err)
			}
			c := byType[h.want]
			c[1]++
			switch {
			case got == h.want:
				right++
				c[0]++
			case got != QuestionDefault:
				wrong++
				t.Logf("%s wrong: %q want %s got %s (%.3f vs %s %.3f, nearest %q)", set.name, h.q, h.want, got, tr.BestScore, tr.Runner, tr.RunnerScore, tr.BestExemplar)
			default:
				t.Logf("%s abstain: %q want %s (%s: best %s %.3f, runner %s %.3f)", set.name, h.q, h.want, tr.Abstain, tr.Best, tr.BestScore, tr.Runner, tr.RunnerScore)
			}
			byType[h.want] = c
		}
		var keys []string
		for k := range byType {
			keys = append(keys, string(k))
		}
		sort.Strings(keys)
		for _, k := range keys {
			c := byType[QuestionType(k)]
			t.Logf("%s %-16s %d/%d", set.name, k, c[0], c[1])
		}
		n := len(set.cases)
		t.Logf("held-out %s: %d/%d right, %d wrong type", set.name, right, n, wrong)
		if right*100 < n*35 {
			t.Errorf("held-out %s: %d/%d right, below 35%%", set.name, right, n)
		}
		if wrong*100 > n*15 {
			t.Errorf("held-out %s: %d/%d routed to a wrong type, above 15%%", set.name, wrong, n)
		}
	}
}

// keywordEmbedder is a model-free stand-in for the POTION embedder: one
// dimension per cue word, plus a constant one so no vector is zero.
type keywordEmbedder struct{}

var keywordCues = []string{"when", "many", "me", "should", "now"}

func (keywordEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		v := make([]float32, len(keywordCues)+1)
		v[len(keywordCues)] = 0.2
		for _, w := range strings.Fields(strings.ToLower(strings.Trim(s, "?."))) {
			for j, c := range keywordCues {
				if w == c {
					v[j]++
				}
			}
		}
		out[i] = v
	}
	return out, nil
}

// withRouter swaps the process router for c for the length of the test.
func withRouter(t *testing.T, c *embedClassifier) {
	t.Helper()
	old := routerClassifier
	routerClassifier = c
	t.Cleanup(func() { routerClassifier = old })
}

// fakeRouter routes with keywordEmbedder over a tiny exemplar table: one
// cue word per type, and a cue-free default.
func fakeRouter(threshold, margin float64) *embedClassifier {
	c := newEmbedClassifier("keyword", threshold, margin, false, func() (textEmbedder, error) { return keywordEmbedder{}, nil })
	c.exemplars = map[QuestionType][]string{
		QuestionTemporal:        {"when"},
		QuestionAggregative:     {"many"},
		QuestionSelf:            {"me"},
		QuestionPreference:      {"should"},
		QuestionKnowledgeUpdate: {"now"},
		QuestionDefault:         {"what"},
	}
	return c
}

// regexCorpus is every question the regex tests use plus both held-out
// tables: the router-off checks run over all of them.
func regexCorpus() []string {
	var qs []string
	for _, h := range append(append([]heldOutCase{}, embedHeldOut...), embedHeldOutB...) {
		qs = append(qs, h.q)
	}
	for _, qt := range embedRouterTypes {
		qs = append(qs, embedExemplars[qt]...)
	}
	return append(qs, "how many days ago did I fly", "what do you know about me", "what should I read", "where do I live currently")
}

// The router off (nil or zero Experiment, or another Classifier value
// path never set) is the regex classifier exactly: same type, same trace,
// classifier "regex", no router trace, no recall override.
func TestClassifyQuestionRouterOff(t *testing.T) {
	withRouter(t, newEmbedClassifier("broken", 0, 0, false, func() (textEmbedder, error) {
		t.Fatal("router off must not load the embedder")
		return nil, nil
	}))
	for _, e := range []*Experiment{nil, {}, {TimeFilter: "narrow"}} {
		for _, q := range regexCorpus() {
			qt, et, name := e.classifyQuestion(q)
			if qt != ClassifyQuestion(q) || et != nil || name != classifierRegex {
				t.Fatalf("%+v %q: got %s %v %s, want regex %s", e, q, qt, et, name, ClassifyQuestion(q))
			}
			if ct := e.classifyTrace(q, qt, et); ct != explainClassify(q) {
				t.Fatalf("%q: trace %+v, want %+v", q, ct, explainClassify(q))
			}
			if rx := e.recallFor(qt, name); rx != nil {
				t.Fatalf("%+v %q: recall override %+v", e, q, rx)
			}
		}
	}
}

func TestEmbedRouterRules(t *testing.T) {
	withRouter(t, fakeRouter(0.5, 0.1))
	e := &Experiment{Classifier: "embed"}
	cases := []struct {
		q       string
		want    QuestionType
		abstain string
	}{
		{"When when", QuestionTemporal, ""},
		{"How many many", QuestionAggregative, ""},
		{"Tell me me", QuestionSelf, ""},
		// Two cues equally: the margin rule abstains.
		{"when many", QuestionDefault, "margin"},
		// No cue: every exemplar with no cue is a default one, so default
		// wins outright (or abstains); either way the type is default.
		{"xyz", QuestionDefault, ""},
	}
	for _, c := range cases {
		qt, et, name := e.classifyQuestion(c.q)
		if name != classifierEmbed || et == nil {
			t.Fatalf("%q: classifier %s trace %v", c.q, name, et)
		}
		if qt != c.want || (c.abstain != "" && et.Abstain != c.abstain) {
			t.Errorf("%q: got %s (abstain %q, best %s %.3f runner %s %.3f), want %s abstain %q",
				c.q, qt, et.Abstain, et.Best, et.BestScore, et.Runner, et.RunnerScore, c.want, c.abstain)
		}
		ct := e.classifyTrace(c.q, qt, et)
		if ct.Type != qt || (et.Abstain == "") != (ct.List == classifierEmbed) {
			t.Errorf("%q: classify trace %+v", c.q, ct)
		}
		rx := e.recallFor(qt, name)
		if rx == nil || !rx.TemporalOverride || (rx.TemporalHint != "") != (qt == QuestionTemporal) {
			t.Errorf("%q (%s): recall override %+v", c.q, qt, rx)
		}
	}
	// A threshold no score reaches abstains everything.
	withRouter(t, fakeRouter(1.01, 0))
	if qt, et, _ := e.classifyQuestion("When when"); qt != QuestionDefault || et.Abstain != "below threshold" {
		t.Errorf("threshold: %s %+v", qt, et)
	}
}

func TestEmbedRouterFallback(t *testing.T) {
	withRouter(t, newEmbedClassifier("missing", 0, 0, false, func() (textEmbedder, error) {
		return nil, fmt.Errorf("no model file")
	}))
	e := &Experiment{Classifier: "embed", NoRecency: true}
	for _, q := range regexCorpus() {
		qt, et, name := e.classifyQuestion(q)
		if qt != ClassifyQuestion(q) || et != nil || name != classifierEmbedFallback {
			t.Fatalf("%q: got %s %v %s", q, qt, et, name)
		}
		// The fallback is the regex throughout: no hint override.
		if rx := e.recallFor(qt, name); rx == nil || rx.TemporalOverride || !rx.NoRecency {
			t.Fatalf("%q: recall %+v", q, rx)
		}
	}
}

// Ask under the router: the type, the trace fields, and the temporal hint
// Recall used all follow the router, not the regex lists.
func TestAskEmbedRouter(t *testing.T) {
	withRouter(t, fakeRouter(0.5, 0.1))
	p, _ := newTracePipeline(t, 2)
	ask := func(q string, e *Experiment) *AskTrace {
		tr := &AskTrace{}
		if _, err := p.Ask(q, 0, nil, AskOptions{Now: traceNow, SkipTrimWarning: true, Trace: tr, Experiment: e}); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	last := func(tr *AskTrace) string { return tr.Recalls[len(tr.Recalls)-1].Trace.TemporalHint }
	// "since" makes the db regex temporal; the router says aggregative.
	q := "how many many parquet fixes since then"
	base := ask(q, nil)
	if base.Classifier != "" || base.EmbedClassify != nil || last(base) == "" {
		t.Fatalf("baseline: classifier %q embed %v hint %q", base.Classifier, base.EmbedClassify, last(base))
	}
	got := ask(q, &Experiment{Classifier: "embed"})
	if got.QuestionType != QuestionAggregative || got.Classifier != classifierEmbed || got.EmbedClassify == nil || last(got) != "" {
		t.Fatalf("router: type %s classifier %q hint %q", got.QuestionType, got.Classifier, last(got))
	}
	if got.ResolvedBudget != sizeLimitFromEnv().scaleBudget(budgetForQuestionType(QuestionAggregative)) {
		t.Fatalf("router budget %d", got.ResolvedBudget)
	}
	// No regex temporal cue, but the router says temporal.
	got = ask("when when did parquet break", &Experiment{Classifier: "embed"})
	if got.QuestionType != QuestionTemporal || last(got) != embedTemporalHint {
		t.Fatalf("router temporal: type %s hint %q", got.QuestionType, last(got))
	}
}

// The real router, when its model is cached: deterministic, and each
// paraphrase lands on its type or abstains to default.
func TestEmbedRouterParaphrases(t *testing.T) {
	requirePotion(t, EmbedRouterModel)
	cases := []heldOutCase{
		{"Tell me about myself.", QuestionSelf},
		{"What do you know about my personal life?", QuestionSelf},
		{"What info do you have on me personally?", QuestionSelf},
		{"What are the side projects I've started?", QuestionAggregative},
		{"How long ago did the outage happen?", QuestionTemporal},
		{"Which version of Go are we on now?", QuestionKnowledgeUpdate},
		{"What's my address now that I've moved?", QuestionKnowledgeUpdate},
		{"Recommend a dessert for the dinner party.", QuestionPreference},
		{"What's the name of my landlord?", QuestionDefault},
		{"Which cloud region is production in?", QuestionDefault},
	}
	e := &Experiment{Classifier: "embed"}
	for _, c := range cases {
		qt, et, name := e.classifyQuestion(c.q)
		if name != classifierEmbed {
			t.Fatalf("classifier %s", name)
		}
		if qt != c.want && qt != QuestionDefault {
			t.Errorf("%q: got %s, want %s or default (best %s %.3f, runner %s %.3f, nearest %q)",
				c.q, qt, c.want, et.Best, et.BestScore, et.Runner, et.RunnerScore, et.BestExemplar)
		}
		qt2, et2, _ := e.classifyQuestion(c.q)
		if qt2 != qt || et2.BestScore != et.BestScore || et2.RunnerScore != et.RunnerScore || et2.BestExemplar != et.BestExemplar {
			t.Errorf("%q: not deterministic", c.q)
		}
	}
}
