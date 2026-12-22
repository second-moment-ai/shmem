package benchmarks

import "testing"

// TestCheckResumeRetrieval: a run resumes only over rows retrieved the same
// way, and a file with no recorded mode counts as direct, the only path
// before the mode was recorded.
func TestCheckResumeRetrieval(t *testing.T) {
	cases := []struct {
		env, saved string
		ok         bool
	}{
		{"", "", true},
		{"", retrievalDirect, true},
		{"", retrievalPipeline, false},
		{retrievalPipeline, "", false},
		{retrievalPipeline, retrievalPipeline, true},
		{retrievalPipeline, retrievalPipelineOwnBudget, false},
		{retrievalPipelineOwnBudget, retrievalPipelineOwnBudget, true},
	}
	for _, c := range cases {
		t.Setenv(retrievalEnv, c.env)
		err := checkResumeRetrieval(c.saved)
		if (err == nil) != c.ok {
			t.Errorf("%s=%q: checkResumeRetrieval(%q) = %v, want ok=%v", retrievalEnv, c.env, c.saved, err, c.ok)
		}
	}
}

func TestValidRetrievalMode(t *testing.T) {
	for v, want := range map[string]bool{
		"": true, retrievalDirect: true, retrievalPipeline: true,
		retrievalPipelineOwnBudget: true, "Pipeline": false, "1": false,
	} {
		if got := validRetrievalMode(v); got != want {
			t.Errorf("validRetrievalMode(%q) = %v, want %v", v, got, want)
		}
	}
}
