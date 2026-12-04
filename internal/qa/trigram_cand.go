package qa

import (
	"fmt"
	"strconv"
	"strings"
)

// TrigramCandEnv names the environment variable the replays read to set
// Experiment.TrigramCand (ParseTrigramCand gives its syntax). The qa package
// never reads it itself.
const TrigramCandEnv = "SHMEM_EXP_TRIGRAM_CAND"

// TrigramCand adds a rarity-weighted character trigram candidate source to
// every recall, fused with the keyword and embedding rankings
// (db.RecallExperiment.TrigramWeight and TrigramCandidates). Query
// expansion's rewrites each run their own recall, so their terms reach the
// trigram source too.
type TrigramCand struct {
	// Weight is the trigram ranking's rank-fusion weight (the keyword
	// ranking's is 0.4).
	Weight float64 `json:"weight"`
	// Candidates is the trigram source's candidate limit on the capped
	// path; 0 keeps the shared per-index limit.
	Candidates int `json:"candidates,omitempty"`
}

// ParseTrigramCand reads "weight[:candidates]", for example "0.2" or
// "0.2:100". An empty string or a zero weight is off (nil).
func ParseTrigramCand(v string) (*TrigramCand, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("trigram candidates %q: want weight[:candidates]", v)
	}
	w, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil || w < 0 || w > 10 {
		return nil, fmt.Errorf("trigram candidates %q: weight must be in [0, 10]", v)
	}
	if w == 0 {
		return nil, nil
	}
	tc := &TrigramCand{Weight: w}
	if len(parts) > 1 {
		n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("trigram candidates %q: candidates must be a non-negative integer", v)
		}
		tc.Candidates = n
	}
	return tc, nil
}
