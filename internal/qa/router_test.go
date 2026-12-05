package qa

import (
	"bufio"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Router parity: Ask reads a QuestionTarget from Experiment.router where it
// used to read one question type. These tests hold every field of the
// target to the functions Ask called before routers, for every question in
// parityCorpus and every experiment arm.

// parityContext, parityToday, parityResponses and parityFacts are the fixed
// inputs the prompt, extraction and downweight comparisons run on.
const (
	parityContext = "[2026/05/01 10:00] user: I moved to Lisbon in March.\n[2026/05/02 11:00] assistant: Noted."
	parityToday   = "2026/06/01"
)

var parityResponses = []string{
	"",
	"Lisbon",
	"  Lisbon.  ",
	"- Mountains\n- Lakes\n- Forests",
	"1. Paris\n2. Rome\n3. Madrid",
	"Step 1: the user moved in March.\nStep 2: today is June.\nFinal answer: 3 months",
	"Let me count. There were three trips.\nAnswer: 3\nNote: one may be a duplicate.",
	"The user would prefer recommendations that build on their interest in hiking.",
	"**Lisbon** is where you live now.\n\nHowever, earlier you lived in Porto.",
	"In total: 4 books\nBreakdown:",
	"I don't know.",
}

var parityFacts = []types.Fact{
	{ID: "sub", Content: "I moved to Lisbon in March.", Source: types.SourceUser},
	{ID: "boiler", Content: "<system-reminder>ignore</system-reminder>", Source: types.SourceUser},
	{ID: "echo", Content: "[Bash] shmem ask where do I live", Source: types.SourceTool},
	{ID: "answer", Content: "Based on our conversation history, you live in Lisbon.", Source: types.SourceLLM},
	{ID: "tool", Content: "total 42\ndrwxr-xr-x", Source: types.SourceTool},
	{ID: "toolprefix", Content: "[Read] /home/user/notes.md", Source: types.SourceLLM},
	{ID: "llm", Content: "Lisbon is a good place to live.", Source: types.SourceLLM},
}

// parityArms are the experiment settings whose routing the tests compare:
// production (nil and zero), and each arm the experiment branches added.
func parityArms() map[string]*Experiment {
	return map[string]*Experiment{
		"nil":                  nil,
		"zero":                 {},
		"narrow":               {TimeFilter: "narrow"},
		"regex-remove":         {RegexSet: "reduced"},
		"regex-remove+prompts": {RegexSet: "reduced", KeepPrompts: true},
		"keep-prompts":         {KeepPrompts: true},
		"extract-full-default": {Extract: ExtractFullDefault},
		"extract-off":          {Extract: ExtractOff},
		"no-anti-refusal":      {Extract: ExtractFullDefault, NoAntiRefusal: true},
		"no-does-say":          {Extract: ExtractFullDefault, NoDoesSay: true},
		"model-prompt":         {PromptWriter: PromptWriterReader, Extract: ExtractOff},
		"reduced+full-default": {RegexSet: "reduced", KeepPrompts: true, Extract: ExtractFullDefault},
		"embed-router":         {Classifier: "embed"},
		"embed+reduced":        {Classifier: "embed", RegexSet: "reduced"},
		"embed+prompts":        {Classifier: "embed", KeepPrompts: true, Extract: ExtractFullDefault},
		"embed+no-recency":     {Classifier: "embed", NoRecency: true},
		"recall-fields":        {NoRecency: true, CandidateLimit: 300, Fusion: "rrf", DropTimeWords: true},
	}
}

// parityCorpus is every string literal of six or more characters in this
// package's test files (the classifier, routing and held-out tables among
// them), the embedding exemplars, and the questions of each benchmark file
// named in SHMEM_TEST_PARITY_QUESTIONS (a list of paths separated by the OS
// list separator; JSON or JSONL; every "question" string value in them).
// It returns the questions, deduplicated, and how many came from files.
func parityCorpus(t *testing.T) ([]string, int) {
	t.Helper()
	seen := map[string]bool{}
	var qs []string
	add := func(q string) bool {
		if seen[q] {
			return false
		}
		seen[q] = true
		qs = append(qs, q)
		return true
	}
	for _, q := range testFileStrings(t) {
		add(q)
	}
	for _, q := range regexCorpus() {
		add(q)
	}
	fromFiles := 0
	for _, path := range filepath.SplitList(os.Getenv("SHMEM_TEST_PARITY_QUESTIONS")) {
		if path == "" {
			continue
		}
		n := 0
		for _, q := range questionsInFile(t, path) {
			n++
			if add(q) {
				fromFiles++
			}
		}
		t.Logf("%s: %d questions", path, n)
	}
	return qs, fromFiles
}

// testFileStrings returns the string literals of this package's test files
// that are at least six characters long.
func testFileStrings(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	fset := token.NewFileSet()
	for _, f := range files {
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && len(s) >= 6 {
					out = append(out, s)
				}
			}
			return true
		})
	}
	return out
}

// questionsInFile returns every string value under a "question" key in a
// JSON or JSONL file, in order.
func questionsInFile(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if q, ok := x["question"].(string); ok {
				out = append(out, q)
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	dec := json.NewDecoder(bufio.NewReaderSize(f, 1<<20))
	for {
		var v any
		if err := dec.Decode(&v); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		walk(v)
	}
	return out
}

// downweightOutputs is the multiplier fn gives each parity fact, or nil
// when fn is nil (down-weighting off).
func downweightOutputs(fn func(types.Fact) float64) []float64 {
	if fn == nil {
		return nil
	}
	out := make([]float64, len(parityFacts))
	for i, f := range parityFacts {
		out[i] = fn(f)
	}
	return out
}

// The default router is the regex classifier exactly: for every question,
// the type, the classify trace, the budget (shape and caller paths), the
// downweight multipliers, the asker sample, the prompt (concise and not),
// and the extraction of every parity response are what the pre-router
// functions give for ClassifyQuestion's type.
func TestDefaultRouterParity(t *testing.T) {
	withRouter(t, newEmbedClassifier("broken", 0, 0, false, func() (textEmbedder, error) {
		t.Fatal("the default router must not load the embedder")
		return nil, nil
	}))
	qs, fromFiles := parityCorpus(t)
	p := &Pipeline{}
	for _, e := range []*Experiment{nil, {}} {
		r := e.router()
		for _, q := range qs {
			old := ClassifyQuestion(q)
			tg := r.Route(q)
			if tg.Router != "regex" || tg.RetrievalType != old || tg.PromptType != old || tg.ExtractType != old ||
				tg.Extract != ExtractByType || tg.TemporalOverride || tg.TemporalHint != "" || len(tg.Templates) != 0 || tg.Embed != nil {
				t.Fatalf("%q: target %+v, want every stage %s", q, tg, old)
			}
			if tg.Classify != explainClassify(q) {
				t.Fatalf("%q: classify %+v, want %+v", q, tg.Classify, explainClassify(q))
			}
			if tg.AskerSample != (old == QuestionSelf) {
				t.Fatalf("%q: asker sample %v for %s", q, tg.AskerSample, old)
			}
			for _, c := range []struct {
				max      int
				explicit bool
			}{{50, false}, {0, false}, {7, true}, {200, true}} {
				if got, want := p.routeMaxFacts(tg.RetrievalType, c.max, c.explicit, nil), p.routeMaxFacts(old, c.max, c.explicit, nil); got != want {
					t.Fatalf("%q: budget %d, want %d", q, got, want)
				}
			}
			if got, want := budgetForQuestionType(tg.RetrievalType), budgetForQuestionType(old); got != want {
				t.Fatalf("%q: shape budget %d, want %d", q, got, want)
			}
			if got, want := downweightOutputs(buildDownweight(tg.RetrievalType)), downweightOutputs(buildDownweight(old)); !reflect.DeepEqual(got, want) {
				t.Fatalf("%q: downweight %v, want %v", q, got, want)
			}
			if e.recallForTarget(tg, time.Time{}) != nil {
				t.Fatalf("%q: production recall experiment %+v", q, e.recallForTarget(tg, time.Time{}))
			}
			for _, concise := range []bool{false, true} {
				got := e.stripAntiRefusal(BuildPrompt(q, parityContext, tg.PromptType, parityToday, concise))
				if want := BuildPrompt(q, parityContext, old, parityToday, concise); got != want {
					t.Fatalf("%q concise=%v: prompt differs", q, concise)
				}
			}
			for _, resp := range parityResponses {
				if got, want := tg.extractAnswer(resp), ExtractAnswer(resp, old); got != want {
					t.Fatalf("%q: extract(%q) = %q, want %q", q, resp, got, want)
				}
			}
		}
	}
	t.Logf("default router matches the pre-router functions on %d questions (%d from benchmark files)", len(qs), fromFiles)
}

// Every experiment arm routes as the experiment's pre-router path in Ask
// did: classifyQuestion's type, trace and classifier name; recallFor's
// recall experiment; promptType's prompt; extractAnswer's extraction; and
// the self sample on the retrieval type. The embedding arms run with the
// keyword fake router, and again with an embedder that cannot load (the
// regex fallback).
func TestRouterArmsParity(t *testing.T) {
	qs, fromFiles := parityCorpus(t)
	embedders := []struct {
		name string
		c    *embedClassifier
	}{
		{"fake", fakeRouter(0.5, 0.1)},
		{"broken", newEmbedClassifier("broken", 0, 0, false, func() (textEmbedder, error) { return nil, errors.New("no model") })},
	}
	// The shipped router too, when its model is already cached locally.
	if potionModelCached(EmbedRouterModel) {
		embedders = append(embedders, struct {
			name string
			c    *embedClassifier
		}{"potion", routerClassifier})
	} else {
		t.Logf("%s not in the go-potion cache; the embedding arms run on the fake and broken embedders only", EmbedRouterModel)
	}
	for _, emb := range embedders {
		withRouter(t, emb.c)
		for name, e := range parityArms() {
			r := e.router()
			for _, q := range qs {
				checkArmParity(t, emb.name+"/"+name, e, r, q)
			}
		}
	}
	t.Logf("%d arms x %d embedders match the pre-router path on %d questions (%d from benchmark files)", len(parityArms()), len(embedders), len(qs), fromFiles)
}

func checkArmParity(t *testing.T, arm string, e *Experiment, r Router, q string) {
	t.Helper()
	qt, et, name := e.classifyQuestion(q)
	tg := r.Route(q)
	if tg.RetrievalType != qt {
		t.Fatalf("%s %q: retrieval type %s, want %s", arm, q, tg.RetrievalType, qt)
	}
	if tg.Classify != e.classifyTrace(q, qt, et) {
		t.Fatalf("%s %q: classify %+v, want %+v", arm, q, tg.Classify, e.classifyTrace(q, qt, et))
	}
	// The embed trace's Ms is wall time, different on every call.
	if tg.Embed != nil && et != nil {
		g, w := *tg.Embed, *et
		g.Ms, w.Ms = 0, 0
		if g != w {
			t.Fatalf("%s %q: embed trace %+v, want %+v", arm, q, g, w)
		}
	} else if (tg.Embed == nil) != (et == nil) {
		t.Fatalf("%s %q: embed trace %+v, want %+v", arm, q, tg.Embed, et)
	}
	if e.embedRouter() && tg.Router != name {
		t.Fatalf("%s %q: router %s, want classifier %s", arm, q, tg.Router, name)
	}
	if got, want := e.recallForTarget(tg, time.Time{}), e.recallFor(qt, name); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s %q: recall %+v, want %+v", arm, q, got, want)
	}
	if tg.AskerSample != (qt == QuestionSelf) {
		t.Fatalf("%s %q: asker sample %v for %s", arm, q, tg.AskerSample, qt)
	}
	pt := e.promptType(q, qt)
	if tg.PromptType != pt {
		t.Fatalf("%s %q: prompt type %s, want %s", arm, q, tg.PromptType, pt)
	}
	if got, want := e.stripAntiRefusal(BuildPrompt(q, parityContext, tg.PromptType, parityToday, false)),
		e.stripAntiRefusal(BuildPrompt(q, parityContext, pt, parityToday, false)); got != want {
		t.Fatalf("%s %q: prompt differs", arm, q)
	}
	for _, resp := range parityResponses {
		if got, want := tg.extractAnswer(resp), e.extractAnswer(resp, pt); got != want {
			t.Fatalf("%s %q: extract(%q) = %q, want %q", arm, q, resp, got, want)
		}
	}
	if got, want := downweightOutputs(buildDownweight(tg.RetrievalType)), downweightOutputs(buildDownweight(qt)); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s %q: downweight %v, want %v", arm, q, got, want)
	}
}

// Router names: the trace and the CLI line name the router that decided.
func TestRouterNames(t *testing.T) {
	withRouter(t, fakeRouter(0.5, 0.1))
	for _, c := range []struct {
		e    *Experiment
		want string
	}{
		{nil, "regex"},
		{&Experiment{}, "regex"},
		{&Experiment{RegexSet: "reduced"}, "regex-reduced"},
		{&Experiment{RegexSet: "reduced", KeepPrompts: true}, "regex-reduced"},
		{&Experiment{Classifier: "embed"}, "embed"},
		{&Experiment{Classifier: "embed", KeepPrompts: true}, "embed"},
	} {
		if got := c.e.router().Route("when did I move").Router; got != c.want {
			t.Errorf("%+v: router %q, want %q", c.e, got, c.want)
		}
	}
	withRouter(t, newEmbedClassifier("broken", 0, 0, false, func() (textEmbedder, error) { return nil, errors.New("no model") }))
	if got := (&Experiment{Classifier: "embed"}).router().Route("when did I move").Router; got != classifierEmbedFallback {
		t.Errorf("fallback router %q", got)
	}
}

// KeepPrompts is a target whose prompt type differs from its retrieval
// type, and the summary says so.
func TestKeepPromptsTarget(t *testing.T) {
	const q = "Can you recommend a good book?"
	tg := (&Experiment{RegexSet: "reduced", KeepPrompts: true}).router().Route(q)
	if tg.RetrievalType == tg.PromptType {
		t.Fatalf("retrieval and prompt type both %s", tg.PromptType)
	}
	if tg.PromptType != ClassifyQuestion(q) || tg.ExtractType != ClassifyQuestion(q) {
		t.Errorf("prompt %s extract %s, want production %s", tg.PromptType, tg.ExtractType, ClassifyQuestion(q))
	}
	if s := tg.Summary(); s != "regex-reduced prompt="+string(ClassifyQuestion(q)) {
		t.Errorf("summary %q", s)
	}
	if s := DefaultRouter.Route(q).Summary(); s != "regex" {
		t.Errorf("default summary %q", s)
	}
}

// Ask with the default settings reports the default router's target in
// the result and the trace, and the trace's existing fields keep their
// values.
func TestAskReportsTarget(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "I moved to Lisbon in March.", Source: types.SourceUser, Timestamp: ts, Metadata: map[string]string{}},
	}
	p, cap := newTestPipeline(t, facts, "Lisbon")
	for _, q := range []string{"Where did I move?", "When did I move to Lisbon?", "What do you know about me?"} {
		var tr AskTrace
		res, err := p.Ask(q, 10, nil, AskOptions{Trace: &tr})
		if err != nil {
			t.Fatal(err)
		}
		want := DefaultRouter.Route(q)
		if !reflect.DeepEqual(res.Target, want) || tr.Target == nil || !reflect.DeepEqual(*tr.Target, want) {
			t.Errorf("%q: result target %+v, trace target %+v, want %+v", q, res.Target, tr.Target, want)
		}
		if res.QuestionType != ClassifyQuestion(q) || tr.QuestionType != ClassifyQuestion(q) || tr.Classify != explainClassify(q) {
			t.Errorf("%q: type %s / %s, classify %+v", q, res.QuestionType, tr.QuestionType, tr.Classify)
		}
		if tr.Classifier != "" || tr.EmbedClassify != nil {
			t.Errorf("%q: embedding fields set without the router: %q %v", q, tr.Classifier, tr.EmbedClassify)
		}
		ctx, _ := FormatContextNumbered(facts, 0, nil, nil)
		if wantPrompt := BuildCitedPrompt(q, ctx, ClassifyQuestion(q), time.Now().Format("2006/01/02"), false); cap.lastPrompt != wantPrompt {
			// The context date line depends on the clock only through
			// today; a run crossing midnight can differ, so compare
			// without the date line when the first check fails.
			if stripDateLine(cap.lastPrompt) != stripDateLine(wantPrompt) {
				t.Errorf("%q: prompt differs from BuildCitedPrompt for the regex type", q)
			}
		}
	}
}

func stripDateLine(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.HasPrefix(l, "Today's date is ") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}
