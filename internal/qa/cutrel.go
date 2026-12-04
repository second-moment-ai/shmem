package qa

import (
	"fmt"
	"math"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// CutRelevanceEnv names the environment variable the replays read to set
// Experiment.CutRelevance (ParseCutRelevance gives its syntax). The qa
// package never reads it itself.
const CutRelevanceEnv = "SHMEM_EXP_CUT_REL"

// CutRelevance changes how the size limit's "rel" cut (SizeLimit) scores
// the passages of a long fact. The window sizes and the character budget
// are unchanged; only the passage scores move.
type CutRelevance struct {
	// IDF weights each gram by its rarity among the candidate facts (the
	// list the cut runs over), so a gram most candidates contain, such as
	// a common word piece, counts for little and a rare identifier for
	// much. Off, every gram weighs 1.
	IDF bool `json:"idf,omitempty"`
	// Expansion adds the grams of the query-expansion rewrites
	// (QueryExpansion) to the question's. No effect without rewrites.
	Expansion bool `json:"expansion,omitempty"`
}

// ParseCutRelevance reads a "+"-joined set of "idf" and "exp", for example
// "idf", "exp" or "idf+exp". An empty string is off (nil).
func ParseCutRelevance(v string) (*CutRelevance, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	cr := &CutRelevance{}
	for _, p := range strings.Split(v, "+") {
		switch strings.TrimSpace(p) {
		case "idf":
			cr.IDF = true
		case "exp":
			cr.Expansion = true
		default:
			return nil, fmt.Errorf("cut relevance %q: want idf, exp or idf+exp", v)
		}
	}
	return cr, nil
}

func (e *Experiment) cutRelevance() *CutRelevance {
	if e == nil || e.CutRelevance == nil || (!e.CutRelevance.IDF && !e.CutRelevance.Expansion) {
		return nil
	}
	return e.CutRelevance
}

// gramWeights returns the weighted grams the cut scores passages by, for
// question, its rewrites, and the candidate facts.
func (cr *CutRelevance) gramWeights(question string, rewrites []string, facts []types.Fact) map[string]float64 {
	grams := ngrams(question)
	if cr.Expansion {
		for _, r := range rewrites {
			for g := range ngrams(r) {
				grams[g] = true
			}
		}
	}
	w := make(map[string]float64, len(grams))
	for g := range grams {
		w[g] = 1
	}
	if !cr.IDF || len(facts) == 0 {
		return w
	}
	// Document frequency over the candidates: one pass over each fact's
	// grams, counting each wanted gram once per fact.
	df := make(map[string]int, len(grams))
	seen := make(map[string]int, len(grams)) // gram -> last fact index + 1
	for i, f := range facts {
		lc := strings.ToLower(f.Content)
		for j := 0; j+ngramN <= len(lc); j++ {
			g := lc[j : j+ngramN]
			if !grams[g] || seen[g] == i+1 {
				continue
			}
			seen[g] = i + 1
			df[g]++
		}
	}
	n := float64(len(facts))
	for g := range w {
		d := float64(df[g])
		// BM25's idf: near 0 for a gram every candidate holds, largest for
		// one only a single candidate holds.
		w[g] = math.Log(1 + (n-d+0.5)/(d+0.5))
	}
	return w
}

// cutFactsWith is cutFacts with the passage scoring CutRelevance sets;
// cr nil is cutFacts. Only the "rel" mode and the relevant tail of
// "headrel" score passages; "head" is unchanged.
func (sl *SizeLimit) cutFactsWith(cr *CutRelevance, question string, rewrites []string, facts []types.Fact) []types.Fact {
	if sl == nil || cr == nil {
		return sl.cutFacts(question, facts)
	}
	var w map[string]float64 // built on the first long fact
	out := make([]types.Fact, len(facts))
	for i, f := range facts {
		if len(f.Content) > sl.Chars {
			if w == nil {
				w = cr.gramWeights(question, rewrites, facts)
			}
			f.Content = sl.cutWeighted(w, f.Content)
		}
		out[i] = f
	}
	return out
}

// cutWeighted is cut with weighted grams in place of the question's.
func (sl *SizeLimit) cutWeighted(w map[string]float64, content string) string {
	if len(content) <= sl.Chars {
		return content
	}
	toTokens := func(chars int) int { return max(1, int(float64(chars)/3.5)) }
	switch sl.Mode {
	case SizeLimitHead:
		return headSlice(content, sl.Chars)
	case SizeLimitHeadRelevant:
		h := sl.Chars / 4
		head := strings.TrimSpace(content[:snapEnd(content, h)])
		rest := content[len(head):]
		tail := selectWeightedSlice(w, rest, toTokens(sl.Chars-len(head)))
		if tail == "" {
			return head + "\n[…]"
		}
		return head + "\n[…]\n" + tail
	default:
		return selectWeightedSlice(w, content, toTokens(sl.Chars))
	}
}
