package qa

import (
	"fmt"
	"strconv"
	"strings"
)

// HybridEnv names the environment variable the replays read to set
// Experiment.Hybrid (ParseHybrid gives its syntax). The qa package never
// reads it itself. It tunes the fusion of keyword and embedding candidates;
// the embedding index itself is turned on as in production, by
// SHMEM_EMBED_MODEL (and SHMEM_EMBED_PROVIDER).
const HybridEnv = "SHMEM_EXP_HYBRID"

// Hybrid tunes how embedding candidates join keyword candidates in every
// recall (db.RecallExperiment.EmbeddingWeight and EmbeddingCandidates).
type Hybrid struct {
	// Weight is the embedding ranking's rank-fusion weight (production
	// 0.4, next to the keyword ranking's 0.4); 0 keeps production.
	Weight float64 `json:"weight,omitempty"`
	// Candidates is the embedding index's candidate limit on the capped
	// path; 0 keeps the shared per-index limit.
	Candidates int `json:"candidates,omitempty"`
}

// minHybridWeight is the smallest embedding weight ParseHybrid accepts: the
// full-scan floor under rank fusion is derived from a minimum index weight
// of 0.1, and a smaller weight could rank genuine matches under it.
const minHybridWeight = 0.1

// ParseHybrid reads "weight[:candidates]", for example "0.4", "0.8:200" or
// "0:300" (production weight, 300 candidates). An empty string is off (nil).
func ParseHybrid(v string) (*Hybrid, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("hybrid %q: want weight[:candidates]", v)
	}
	w, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil || (w != 0 && w < minHybridWeight) || w > 10 {
		return nil, fmt.Errorf("hybrid %q: weight must be 0 or in [%g, 10]", v, minHybridWeight)
	}
	h := &Hybrid{Weight: w}
	if len(parts) > 1 {
		n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("hybrid %q: candidates must be a non-negative integer", v)
		}
		h.Candidates = n
	}
	if h.Weight == 0 && h.Candidates == 0 {
		return nil, nil
	}
	return h, nil
}
