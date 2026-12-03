package qa

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RecencyPriorEnv names the environment variable the replays read to turn
// on Experiment.RecencyPrior (ParseRecencyPrior gives its syntax). The qa
// package never reads it itself.
const RecencyPriorEnv = "SHMEM_EXP_RECENCY_PRIOR"

// RecencyPrior lifts newer facts in every recall (db.RecallExperiment's
// recency lift, ages measured from the question's time), at full strength
// for a question that asks about recent work or the latest state, and at
// OtherWeight for every other question.
//
// A question asks about recent work or the latest state when
// DetectRecentWork matches it or, under Detector "last+latest", when the
// router's retrieval type is knowledge-update (the production classifier's
// "current", "latest", "right now" cues). No new patterns.
type RecencyPrior struct {
	// HalfLife is the lift's half-life (> 0).
	HalfLife time.Duration `json:"half_life"`
	// OtherWeight scales the lift for the questions not detected; 0 is no
	// lift for them.
	OtherWeight float64 `json:"other_weight,omitempty"`
	// Detector is "last" (DetectRecentWork only) or "last+latest".
	Detector string `json:"detector"`
}

// Recency prior detectors.
const (
	RecencyPriorLast       = "last"
	RecencyPriorLastLatest = "last+latest"
)

// ParseRecencyPrior reads "half_life[:other_weight[:detector]]", for
// example "24h", "24h:0.1" or "24h:0:last+latest"; the half-life is a Go
// duration. The detector defaults to "last". An empty string is off (nil).
func ParseRecencyPrior(v string) (*RecencyPrior, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 3 {
		return nil, fmt.Errorf("recency prior %q: want half_life[:other_weight[:detector]]", v)
	}
	h, err := time.ParseDuration(strings.TrimSpace(parts[0]))
	if err != nil || h <= 0 {
		return nil, fmt.Errorf("recency prior %q: half-life must be a positive duration", v)
	}
	rp := &RecencyPrior{HalfLife: h, Detector: RecencyPriorLast}
	if len(parts) > 1 {
		w, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err != nil || w < 0 || w > 1 {
			return nil, fmt.Errorf("recency prior %q: other weight must be in [0, 1]", v)
		}
		rp.OtherWeight = w
	}
	if len(parts) > 2 {
		switch d := strings.TrimSpace(parts[2]); d {
		case RecencyPriorLast, RecencyPriorLastLatest:
			rp.Detector = d
		default:
			return nil, fmt.Errorf("recency prior %q: detector must be %q or %q", v, RecencyPriorLast, RecencyPriorLastLatest)
		}
	}
	return rp, nil
}

// recencyPrior returns the experiment's setting, nil when off.
func (e *Experiment) recencyPrior() *RecencyPrior {
	if e == nil || e.RecencyPrior == nil || e.RecencyPrior.HalfLife <= 0 {
		return nil
	}
	return e.RecencyPrior
}

// detects reports whether the prior treats a question routed to t, whose
// text is question, as asking about recent work or the latest state.
func (rp *RecencyPrior) detects(question string, t QuestionTarget) bool {
	if DetectRecentWork(question) {
		return true
	}
	return rp.Detector == RecencyPriorLastLatest && t.RetrievalType == QuestionKnowledgeUpdate
}

// recencyPriorRouter marks another router's targets with RecentWork as the
// RecencyPrior detector reads them.
type recencyPriorRouter struct {
	inner Router
	prior *RecencyPrior
}

func (r recencyPriorRouter) Route(question string) QuestionTarget {
	t := r.inner.Route(question)
	t.RecentWork = r.prior.detects(question, t)
	return t
}

// weightFor is the lift weight for a question routed to t: 1 when detected,
// OtherWeight otherwise.
func (rp *RecencyPrior) weightFor(t QuestionTarget) float64 {
	if t.RecentWork {
		return 1
	}
	return rp.OtherWeight
}
