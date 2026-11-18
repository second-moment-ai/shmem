package db

import "testing"

func TestTemporalHintRegexSet(t *testing.T) {
	reduced := &RecallExperiment{RegexSet: RegexSetReduced}
	for _, c := range []struct {
		q          string
		prod, want string
	}{
		// Removed: no hint under the reduced set.
		{"what did I eat yesterday", "yesterday", ""},
		{"where did I go last week", "last week", ""},
		{"what did I do last friday", "last friday", ""},
		{"what did I read before the trip", "before", ""},
		{"what changed since the move", "since", ""},
		{"I moved three months ago, where", "ago", ""},
		// Kept.
		{"when did I start", "when did", "when did"},
		{"how long ago did I move", "how long ago", "how long ago"},
		{"how many days until the trip", "how many days", "how many days"},
		{"what was the last time I swam", "last time", "last time"},
		{"my most recent purchase", "most recent", "most recent"},
		{"what is my name", "", ""},
	} {
		for _, x := range []*RecallExperiment{nil, {}, {NoRecency: true}} {
			if got := classifyTemporalRegexWith(x.temporalPatterns(), c.q); got != c.prod {
				t.Errorf("production %q = %q, want %q", c.q, got, c.prod)
			}
		}
		if got := classifyTemporalRegex(c.q); got != c.prod {
			t.Errorf("classifyTemporalRegex(%q) = %q, want %q", c.q, got, c.prod)
		}
		if got := classifyTemporalRegexWith(reduced.temporalPatterns(), c.q); got != c.want {
			t.Errorf("reduced %q = %q, want %q", c.q, got, c.want)
		}
		i, _ := temporalPatternMatchWith(reduced.temporalPatterns(), c.q)
		if (i >= 0) != (c.want != "") {
			t.Errorf("reduced trace %q: index %d, hint %q", c.q, i, c.want)
		}
	}
	if len(temporalPatterns)-len(temporalPatternsReduced) != len(temporalPatternsRemoved) {
		t.Errorf("%d -> %d patterns, want %d removed", len(temporalPatterns), len(temporalPatternsReduced), len(temporalPatternsRemoved))
	}
}
