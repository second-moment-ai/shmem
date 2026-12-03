package qa

import "testing"

func TestParseHybrid(t *testing.T) {
	for _, c := range []struct {
		in      string
		want    *Hybrid
		wantErr bool
	}{
		{"", nil, false},
		{"0", nil, false},
		{"0.4", &Hybrid{Weight: 0.4}, false},
		{"0.8:200", &Hybrid{Weight: 0.8, Candidates: 200}, false},
		{"0:300", &Hybrid{Candidates: 300}, false},
		{"0.05", nil, true},
		{"x", nil, true},
		{"0.4:-1", nil, true},
		{"0.4:1:2", nil, true},
	} {
		got, err := ParseHybrid(c.in)
		if (err != nil) != c.wantErr {
			t.Fatalf("%q: err %v", c.in, err)
		}
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Fatalf("%q: got %+v want %+v", c.in, got, c.want)
		}
	}
}

func TestHybridPassesToRecall(t *testing.T) {
	e := &Experiment{Hybrid: &Hybrid{Weight: 0.8, Candidates: 150}}
	rx := e.recall()
	if rx == nil || rx.EmbeddingWeight != 0.8 || rx.EmbeddingCandidates != 150 {
		t.Fatalf("recall() = %+v", rx)
	}
}
