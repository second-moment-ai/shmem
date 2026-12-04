package qa

import "testing"

func TestParseTrigramCand(t *testing.T) {
	for _, c := range []struct {
		in      string
		want    *TrigramCand
		wantErr bool
	}{
		{"", nil, false},
		{"0", nil, false},
		{"0.2", &TrigramCand{Weight: 0.2}, false},
		{"0.2:100", &TrigramCand{Weight: 0.2, Candidates: 100}, false},
		{"x", nil, true},
		{"-1", nil, true},
		{"0.2:-3", nil, true},
		{"0.2:1:2", nil, true},
	} {
		got, err := ParseTrigramCand(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("%q: err %v", c.in, err)
			continue
		}
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%q: got %+v, want %+v", c.in, got, c.want)
		}
	}
}

func TestTrigramCandPassesToRecall(t *testing.T) {
	e := &Experiment{TrigramCand: &TrigramCand{Weight: 0.3, Candidates: 50}}
	rx := e.recall()
	if rx == nil || rx.TrigramWeight != 0.3 || rx.TrigramCandidates != 50 {
		t.Fatalf("recall() = %+v", rx)
	}
	if (&Experiment{}).recall() != nil {
		t.Fatal("zero experiment should be production (nil)")
	}
}
