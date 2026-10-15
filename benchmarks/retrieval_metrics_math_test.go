package benchmarks

import (
	"math"
	"testing"
)

// The metric definitions are the whole point of the retrieval harness, so they
// get tests that run in CI without the corpus or an API key. A quietly wrong
// recall@k would be worse than no number at all: it would be a number we
// published.

func TestRecallAnyAt(t *testing.T) {
	cases := []struct {
		name  string
		ranks []int
		k     int
		want  bool
	}{
		{"single gold inside k", []int{3}, 5, true},
		{"single gold outside k", []int{7}, 5, false},
		{"one of two inside k", []int{2, 40}, 5, true},
		{"neither inside k", []int{11, 40}, 10, false},
		{"rank 0 means never ranked", []int{0}, 10, false},
		{"rank 0 alongside a hit", []int{0, 1}, 1, true},
		{"boundary: rank equals k", []int{5}, 5, true},
		{"no gold at all", []int{}, 5, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recallAnyAt(tc.ranks, tc.k); got != tc.want {
				t.Errorf("recallAnyAt(%v, %d) = %v, want %v", tc.ranks, tc.k, got, tc.want)
			}
		})
	}
}

func TestRecallAllAt(t *testing.T) {
	cases := []struct {
		name  string
		ranks []int
		k     int
		want  bool
	}{
		{"single gold inside k", []int{3}, 5, true},
		{"both inside k", []int{1, 4}, 5, true},
		{"one outside k", []int{1, 9}, 5, false},
		{"any rank 0 fails", []int{1, 0}, 5, false},
		{"boundary: rank equals k", []int{5, 1}, 5, true},
		// A question with more gold sessions than k can never satisfy
		// recall_all@k. That is a real property of the metric, not a bug,
		// and it is exactly why recall_any is reported alongside it.
		{"more gold than k is unsatisfiable", []int{1, 2, 3}, 2, false},
		{"no gold at all", []int{}, 5, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recallAllAt(tc.ranks, tc.k); got != tc.want {
				t.Errorf("recallAllAt(%v, %d) = %v, want %v", tc.ranks, tc.k, got, tc.want)
			}
		})
	}
}

// TestRecallAnyIsNeverStricterThanAll is the invariant that keeps the two
// definitions from being mixed up: any@k >= all@k, always.
func TestRecallAnyIsNeverStricterThanAll(t *testing.T) {
	rankSets := [][]int{
		{1}, {0}, {1, 2}, {1, 9}, {0, 3}, {4, 4}, {1, 2, 3}, {},
	}
	for _, ranks := range rankSets {
		for _, k := range retrievalKs {
			all := recallAllAt(ranks, k)
			any := recallAnyAt(ranks, k)
			if all && !any {
				t.Errorf("ranks=%v k=%d: recall_all true but recall_any false", ranks, k)
			}
		}
	}
}

func TestNDCGAt(t *testing.T) {
	const eps = 1e-9

	// A perfect ranking — every gold item in the leading positions — is 1.0.
	for _, ranks := range [][]int{{1}, {1, 2}, {1, 2, 3}} {
		if got := ndcgAt(ranks, 5); math.Abs(got-1.0) > eps {
			t.Errorf("ndcgAt(%v, 5) = %v, want 1.0 for a perfect ranking", ranks, got)
		}
	}

	// A single gold item at rank 3: DCG = 1/log2(4) = 0.5, IDCG = 1.
	if got := ndcgAt([]int{3}, 5); math.Abs(got-0.5) > eps {
		t.Errorf("ndcgAt([3], 5) = %v, want 0.5", got)
	}

	// Gold outside the cutoff contributes nothing.
	if got := ndcgAt([]int{9}, 5); got != 0 {
		t.Errorf("ndcgAt([9], 5) = %v, want 0", got)
	}

	// Never-ranked gold (0) must not be treated as a top position.
	if got := ndcgAt([]int{0}, 5); got != 0 {
		t.Errorf("ndcgAt([0], 5) = %v, want 0", got)
	}

	// Ranking two gold items better scores strictly higher.
	better := ndcgAt([]int{1, 2}, 10)
	worse := ndcgAt([]int{1, 8}, 10)
	if !(better > worse) {
		t.Errorf("ndcg should reward higher placement: %v !> %v", better, worse)
	}
}

func TestStratifiedSampleForRetrievalCoversEveryType(t *testing.T) {
	var items []longMemEvalItem
	mix := map[string]int{
		"multi-session":             133,
		"temporal-reasoning":        133,
		"knowledge-update":          78,
		"single-session-user":       70,
		"single-session-assistant":  56,
		"single-session-preference": 30,
	}
	for qtype, n := range mix {
		for i := 0; i < n; i++ {
			items = append(items, longMemEvalItem{QuestionType: qtype})
		}
	}

	got := stratifiedSampleForRetrieval(items, 60)

	seen := make(map[string]int)
	for _, it := range got {
		seen[it.QuestionType]++
	}
	for qtype := range mix {
		if seen[qtype] == 0 {
			t.Errorf("type %q missing from the subsample — a head slice bug would look exactly like this", qtype)
		}
	}
	// The rarest type must survive even though 30/500 of 60 rounds to 4.
	if seen["single-session-preference"] < 1 {
		t.Error("rarest type dropped from the subsample")
	}
}

func TestStratifiedSampleForRetrievalIsDeterministic(t *testing.T) {
	var items []longMemEvalItem
	for i := 0; i < 100; i++ {
		qtype := "a"
		if i%3 == 0 {
			qtype = "b"
		}
		items = append(items, longMemEvalItem{QuestionType: qtype, QuestionID: string(rune('A' + i%26))})
	}
	first := stratifiedSampleForRetrieval(items, 20)
	second := stratifiedSampleForRetrieval(items, 20)
	if len(first) != len(second) {
		t.Fatalf("sample size varies between runs: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i].QuestionID != second[i].QuestionID {
			t.Fatalf("sample is not deterministic at %d: %q vs %q", i, first[i].QuestionID, second[i].QuestionID)
		}
	}
}
