package qa

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseCutRelevance(t *testing.T) {
	for _, tc := range []struct {
		in       string
		idf, exp bool
		isNil    bool
		err      bool
	}{
		{in: "", isNil: true},
		{in: "idf", idf: true},
		{in: "exp", exp: true},
		{in: "idf+exp", idf: true, exp: true},
		{in: " exp + idf ", idf: true, exp: true},
		{in: "bm25", err: true},
	} {
		cr, err := ParseCutRelevance(tc.in)
		if tc.err {
			if err == nil {
				t.Errorf("%q: want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if tc.isNil {
			if cr != nil {
				t.Errorf("%q: want nil", tc.in)
			}
			continue
		}
		if cr.IDF != tc.idf || cr.Expansion != tc.exp {
			t.Errorf("%q: got %+v", tc.in, cr)
		}
	}
}

// Unit weights reproduce SelectRelevantSlice exactly.
func TestSelectWeightedSliceUnitWeights(t *testing.T) {
	content := strings.Repeat("filler words about the thing and nothing more. ", 200) +
		"the zq7x marker sits here. " + strings.Repeat("more of the same filler text. ", 200)
	q := "where is the zq7x marker"
	w := map[string]float64{}
	for g := range ngrams(q) {
		w[g] = 1
	}
	if got, want := selectWeightedSlice(w, content, 100), SelectRelevantSlice(q, content, 100); got != want {
		t.Fatalf("unit weights differ:\n%q\nvs\n%q", got, want)
	}
}

// A passage holding the rare identifier beats one dense with common grams
// once grams are weighted by rarity across the candidates.
func TestCutRelevanceIDFPrefersRareIdentifier(t *testing.T) {
	common := "where is the thing that the other thing is in, there is the thing. "
	long := strings.Repeat("zzzz ", 300) + strings.Repeat(common, 12) +
		strings.Repeat("zzzz ", 300) + "kv9qj " + strings.Repeat("zzzz ", 300)
	others := []types.Fact{}
	for i := 0; i < 8; i++ {
		others = append(others, types.Fact{Content: common})
	}
	facts := append([]types.Fact{{Content: long}}, others...)
	q := "where is the thing kv9qj"
	sl := &SizeLimit{Chars: 300, Mode: SizeLimitRelevant, BudgetPct: 100}

	plain := sl.cutFacts(q, facts)[0].Content
	if strings.Contains(plain, "kv9qj") {
		t.Fatalf("setup: unweighted cut already keeps the identifier: %q", plain)
	}
	got := sl.cutFactsWith(&CutRelevance{IDF: true}, q, nil, facts)[0].Content
	if !strings.Contains(got, "kv9qj") {
		t.Fatalf("idf cut lost the identifier: %q", got)
	}
	for i, f := range sl.cutFactsWith(&CutRelevance{IDF: true}, q, nil, facts)[1:] {
		if f.Content != others[i].Content {
			t.Fatalf("short fact %d changed", i)
		}
	}
}

// Expansion grams let the cut find a passage only a rewrite names.
func TestCutRelevanceExpansionTerms(t *testing.T) {
	long := strings.Repeat("aaaa ", 400) + "the qp4w setting " + strings.Repeat("aaaa ", 400)
	facts := []types.Fact{{Content: long}}
	q := "which option did we change"
	sl := &SizeLimit{Chars: 300, Mode: SizeLimitRelevant, BudgetPct: 100}
	if got := sl.cutFactsWith(&CutRelevance{Expansion: true}, q, nil, facts)[0].Content; strings.Contains(got, "qp4w") {
		t.Fatalf("setup: question alone finds it: %q", got)
	}
	got := sl.cutFactsWith(&CutRelevance{Expansion: true}, q, []string{"qp4w setting"}, facts)[0].Content
	if !strings.Contains(got, "qp4w") {
		t.Fatalf("expansion cut missed the rewrite's term: %q", got)
	}
}

func TestCutFactsWithNilIsCutFacts(t *testing.T) {
	long := strings.Repeat("alpha beta gamma ", 600)
	facts := []types.Fact{{Content: long}, {Content: "short"}}
	sl := &SizeLimit{Chars: 500, Mode: SizeLimitRelevant, BudgetPct: 100}
	a := sl.cutFacts("beta", facts)
	b := sl.cutFactsWith(nil, "beta", []string{"gamma"}, facts)
	for i := range a {
		if a[i].Content != b[i].Content {
			t.Fatalf("fact %d differs", i)
		}
	}
	var off *Experiment
	if off.cutRelevance() != nil {
		t.Fatal("nil experiment should be off")
	}
}
