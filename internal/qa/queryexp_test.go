package qa

import (
	"reflect"
	"testing"
)

func TestParseQueryExpansion(t *testing.T) {
	for _, c := range []struct {
		in   string
		want *QueryExpansion
		bad  bool
	}{
		{"", nil, false},
		{"0.5", &QueryExpansion{Weight: 0.5}, false},
		{"0.3:3", &QueryExpansion{Weight: 0.3, Max: 3}, false},
		{"1:0:20", &QueryExpansion{Weight: 1, K: 20}, false},
		{"0", nil, true},
		{"0.5:9", nil, true},
		{"0.5:2:0", nil, true},
		{"a", nil, true},
	} {
		got, err := ParseQueryExpansion(c.in)
		if (err != nil) != c.bad {
			t.Errorf("%q: err %v", c.in, err)
			continue
		}
		if !c.bad && !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestParseQueryRewrites(t *testing.T) {
	got := ParseQueryRewrites("1. alpha beta\n- \"gamma\"\n\nAlpha Beta\n* delta\n2) e\nf\ng\n")
	want := []string{"alpha beta", "gamma", "delta", "e", "f"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRewritesForDropsQuestionAndCaps(t *testing.T) {
	qe := &QueryExpansion{Weight: 0.5, Max: 2, Rewrites: func(string) []string {
		return []string{"The question?", "a", "b", "c"}
	}}
	got := qe.rewritesFor(nil, "the question?")
	if !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("got %q", got)
	}
}
