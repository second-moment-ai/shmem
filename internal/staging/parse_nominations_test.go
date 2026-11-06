package staging

import "testing"

// The model sometimes follows its array with prose that cites facts as
// [N]; the array is still the answer.
func TestParseNominationsIgnoresTrailingProse(t *testing.T) {
	for _, out := range []string{
		"[]\n\nBoth facts [1] and [2] are already captured, so nothing new.",
		"Here you go:\n[{\"title\":\"t\",\"fact_indices\":[0]}]\nFact [0] is the only new one.",
	} {
		if _, err := parseNominations(out); err != nil {
			t.Errorf("parseNominations(%q): %v", out, err)
		}
	}
	if _, err := parseNominations("no array here"); err == nil {
		t.Error("output with no array should fail")
	}
}
