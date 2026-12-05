package qa

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

func TestParseSizeLimit(t *testing.T) {
	def := defaultSizeLimit
	for _, tc := range []struct {
		in   string
		want *SizeLimit
		bad  bool
	}{
		{"", &def, false},
		{"  ", &def, false},
		{"off", nil, false},
		{"OFF", nil, false},
		{"2000", &SizeLimit{Chars: 2000, Mode: SizeLimitRelevant, BudgetPct: 100}, false},
		{"1000:head", &SizeLimit{Chars: 1000, Mode: SizeLimitHead, BudgetPct: 100}, false},
		{"4000:headrel:150", &SizeLimit{Chars: 4000, Mode: SizeLimitHeadRelevant, BudgetPct: 150}, false},
		{"4000:rel:200", &SizeLimit{Chars: 4000, Mode: SizeLimitRelevant, BudgetPct: 200}, false},
		{"0", nil, true},
		{"-5", nil, true},
		{"abc", nil, true},
		{"2000:tail", nil, true},
		{"2000:rel:0", nil, true},
		{"2000:rel:x", nil, true},
		{"1:2:3:4", nil, true},
	} {
		got, err := ParseSizeLimit(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: want an error, got %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%q: got %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

// The default is on: 4,000 characters, question-relevant passages, and
// the fact budget doubled.
func TestSizeLimitDefaultOn(t *testing.T) {
	t.Setenv(SizeLimitEnv, "")
	sl := sizeLimitFromEnv()
	if sl == nil || *sl != (SizeLimit{Chars: 4000, Mode: SizeLimitRelevant, BudgetPct: 200}) {
		t.Fatalf("default size limit = %+v, want 4000:rel:200", sl)
	}
	if got := sl.String(); got != "4000:rel:200" {
		t.Errorf("String() = %q", got)
	}

	t.Setenv(SizeLimitEnv, "off")
	if sl := sizeLimitFromEnv(); sl != nil {
		t.Errorf("off: got %+v, want nil", sl)
	}
	if got := (*SizeLimit)(nil).String(); got != "off" {
		t.Errorf("nil String() = %q", got)
	}

	t.Setenv(SizeLimitEnv, "2000:head:150")
	if sl := sizeLimitFromEnv(); sl == nil || *sl != (SizeLimit{Chars: 2000, Mode: SizeLimitHead, BudgetPct: 150}) {
		t.Errorf("override: got %+v", sl)
	}
}

// An invalid value warns and keeps the default rather than turning the
// limit off silently.
func TestSizeLimitInvalidEnvWarns(t *testing.T) {
	var stderr bytes.Buffer
	warn.SetOutput(&stderr)
	warn.Reset()
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })

	t.Setenv(SizeLimitEnv, "lots")
	sl := sizeLimitFromEnv()
	if sl == nil || *sl != defaultSizeLimit {
		t.Errorf("invalid value: got %+v, want the default", sl)
	}
	if !strings.Contains(stderr.String(), SizeLimitEnv) {
		t.Errorf("stderr = %q, want a warning naming %s", stderr.String(), SizeLimitEnv)
	}
}

func TestSizeLimitCut(t *testing.T) {
	filler := strings.Repeat("lorem ipsum dolor sit amet ", 400)
	content := "HEADLINE first words " + filler + " the zebracorn deploy failed " + filler
	q := "why did the zebracorn deploy fail?"
	for _, mode := range []string{SizeLimitRelevant, SizeLimitHead, SizeLimitHeadRelevant} {
		sl := &SizeLimit{Chars: 1000, Mode: mode, BudgetPct: 100}
		got := sl.cut(q, content)
		if len(got) > 1000+16 {
			t.Errorf("%s: kept %d chars, want about 1000", mode, len(got))
		}
		if mode != SizeLimitRelevant && !strings.HasPrefix(got, "HEADLINE") {
			t.Errorf("%s: head not kept", mode)
		}
		if mode != SizeLimitHead && !strings.Contains(got, "zebracorn") {
			t.Errorf("%s: matching passage not kept", mode)
		}
		if short := sl.cut(q, "short fact"); short != "short fact" {
			t.Errorf("%s: a short fact changed", mode)
		}
	}
	if got := (*SizeLimit)(nil).cut(q, content); got != content {
		t.Error("nil size limit cut a fact")
	}
}

// cutFacts returns cut copies and leaves the caller's facts as they were.
func TestSizeLimitCutFacts(t *testing.T) {
	long := strings.Repeat("x", 5000)
	facts := []types.Fact{{ID: "a", Content: long}, {ID: "b", Content: "short"}}
	sl := &SizeLimit{Chars: 1000, Mode: SizeLimitHead, BudgetPct: 100}
	out := sl.cutFacts("q", facts)
	if len(out[0].Content) > 1016 || out[1].Content != "short" {
		t.Errorf("cut lengths %d, %q", len(out[0].Content), out[1].Content)
	}
	if facts[0].Content != long {
		t.Error("cutFacts changed its input")
	}
	if got := (*SizeLimit)(nil).cutFacts("q", facts); &got[0] != &facts[0] {
		t.Error("nil size limit should return facts unchanged")
	}
}

func TestSizeLimitScaleBudget(t *testing.T) {
	for _, tc := range []struct {
		sl      *SizeLimit
		in, out int
	}{
		{nil, 120, 120},
		{&SizeLimit{Chars: 1, BudgetPct: 100}, 120, 120},
		{&SizeLimit{Chars: 1, BudgetPct: 150}, 120, 180},
		{&SizeLimit{Chars: 1, BudgetPct: 200}, 25, 50},
		{&SizeLimit{Chars: 1, BudgetPct: 10}, 5, 1}, // never below one fact
		{&SizeLimit{Chars: 1, BudgetPct: 200}, 0, 0},
	} {
		if got := tc.sl.scaleBudget(tc.in); got != tc.out {
			t.Errorf("%v.scaleBudget(%d) = %d, want %d", tc.sl, tc.in, got, tc.out)
		}
	}
}

// The size limit scales the shape-derived budget only. An explicit
// caller value and the operator override are used exactly as given.
func TestRouteMaxFacts_SizeLimitScalesShapeBudgetOnly(t *testing.T) {
	p := &Pipeline{}
	sl := &defaultSizeLimit
	for qt, want := range map[QuestionType]int{
		QuestionDefault:         2 * maxFactsSynthesis,
		QuestionTemporal:        2 * maxFactsTemporal,
		QuestionKnowledgeUpdate: 2 * maxFactsPoint,
	} {
		if got := p.routeMaxFacts(qt, 50, false, sl); got != want {
			t.Errorf("%v: shape budget = %d, want %d", qt, got, want)
		}
	}
	if got := p.routeMaxFacts(QuestionDefault, 50, true, sl); got != 50 {
		t.Errorf("explicit 50 became %d", got)
	}
	if got := p.routeMaxFacts(QuestionDefault, 0, true, sl); got != 2*maxFactsSynthesis {
		t.Errorf("explicit 0 should fall back to the scaled shape budget, got %d", got)
	}
	t.Setenv(envMaxFactsOverride, "9")
	if got := p.routeMaxFacts(QuestionDefault, 50, false, sl); got != 9 {
		t.Errorf("operator override should not be scaled, got %d", got)
	}
}

// End to end: by default a long fact reaches the reader cut to its
// question-relevant passage, the stored fact is untouched, and the cut
// adds no trim note; SHMEM_QA_SIZE_LIMIT=off sends it whole.
func TestAsk_SizeLimitCutsLongFacts(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	filler := strings.Repeat("lorem ipsum dolor sit amet ", 600) // ~16K chars
	long := "build log " + filler + " the zebracorn deploy failed on a missing key " + filler
	facts := []types.Fact{{ID: "1", Content: long, Source: types.SourceTool, Timestamp: ts, Metadata: map[string]string{}}}
	q := "why did the zebracorn deploy fail?"

	t.Setenv(SizeLimitEnv, "")
	p, capture := newTestPipeline(t, facts, "a missing key")
	res, err := p.Ask(q, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(capture.lastPrompt, "zebracorn deploy failed") {
		t.Error("the matching passage did not reach the reader")
	}
	if strings.Count(capture.lastPrompt, "lorem") > 4000/len("lorem ipsum dolor sit amet ") {
		t.Errorf("fact was not cut: prompt is %d chars", len(capture.lastPrompt))
	}
	if res.FactsExcerpted != 0 || res.TrimNote() != "" {
		t.Errorf("the size-limit cut was reported as a budget trim: %+v", res)
	}
	stored, err := p.DB.Store.Get("1")
	if err != nil || stored.Content != long {
		t.Errorf("stored fact changed (err %v)", err)
	}

	t.Setenv(SizeLimitEnv, "off")
	if _, err := p.Ask(q, 10, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(capture.lastPrompt, long) {
		t.Error("with the size limit off the fact should reach the reader whole")
	}
}
