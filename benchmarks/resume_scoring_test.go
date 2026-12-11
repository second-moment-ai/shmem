package benchmarks

import "testing"

// A resumed run keeps its saved rows, so it may only resume a file graded
// the way this run grades. Files written before results carried a scoring
// were graded on an answer cut down from the reply and must not resume.
func TestCheckResumeScoring(t *testing.T) {
	cases := []struct {
		saved string
		ok    bool
	}{
		{currentScoring, true},
		{"", false},
		{"extracted-v0", false},
	}
	for _, c := range cases {
		err := checkResumeScoring(c.saved)
		if (err == nil) != c.ok {
			t.Errorf("checkResumeScoring(%q) = %v, want ok=%v", c.saved, err, c.ok)
		}
	}
}
