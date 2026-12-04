package qa

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/types"
)

// SplitRelEnv names the environment variable the replays read to turn on
// relevance-chosen pieces for split facts (ParseSplitRel gives its
// syntax). The qa package never reads it itself.
const SplitRelEnv = "SHMEM_EXP_SPLIT_REL"

// ParseSplitRel reads "chars[:weight]", for example "4000" or "4000:0.5".
// It turns on SplitGroup (pieces of a split fact compete and count as one
// fact) with Chars = chars, and has the reader get, for each kept split
// fact, the pieces that best match the question rather than its
// best-ranked ones: every piece of the fact is scored by rarity-weighted
// character trigram overlap with the question and its expansion rewrites,
// plus weight times its retrieval rank score (SplitGroup.RankWeight). An
// empty string is off (nil).
func ParseSplitRel(v string) (*SplitGroup, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("split rel %q: want chars[:weight]", v)
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("split rel %q: chars must be a positive integer", v)
	}
	sg := &SplitGroup{Chars: n, Relevant: true}
	if len(parts) == 2 {
		w, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err != nil || w < 0 || w > 100 {
			return nil, fmt.Errorf("split rel %q: weight must be in [0, 100]", v)
		}
		sg.RankWeight = w
	}
	return sg, nil
}

// relQuery is the text a split fact's pieces are scored against: the
// question (weight 1) and each expansion rewrite (weight w).
type relQuery struct {
	question string
	rewrites []string
	weight   float64
}

// relTrim are the characters stripped from both ends of a token before
// its trigrams are taken: sentence punctuation and quoting, not the
// separators inside identifiers and paths.
const relTrim = "\"'`()[]{}<>,;:?!.*"

// relGrams calls fn with each distinct trigram of s's lowercased,
// whitespace-separated tokens (trimmed of relTrim). Trigrams do not span
// tokens.
func relGrams(s string, fn func(g string)) {
	seen := map[string]bool{}
	for _, tok := range strings.FieldsFunc(s, unicode.IsSpace) {
		tok = strings.ToLower(strings.Trim(tok, relTrim))
		for i := 0; i+3 <= len(tok); i++ {
			g := tok[i : i+3]
			if !seen[g] {
				seen[g] = true
				fn(g)
			}
		}
	}
}

// weights returns each query trigram with its weight: 1 for the
// question's, the rewrite weight for those only the rewrites hold.
func (q relQuery) weights() map[string]float64 {
	w := map[string]float64{}
	relGrams(q.question, func(g string) { w[g] = 1 })
	if q.weight > 0 {
		for _, r := range q.rewrites {
			relGrams(r, func(g string) {
				if _, ok := w[g]; !ok {
					w[g] = q.weight
				}
			})
		}
	}
	return w
}

// pickRelevant is pick for SplitGroup.Relevant. For each split fact in
// ranked, every piece (pieces returns them; nil means only the ranked
// ones) gets a score: its rarity-weighted trigram overlap with q, divided
// by the best piece's, plus RankWeight / r for the r-th ranked piece of
// the fact (0 for a piece recall did not rank). The highest-scoring pieces
// are kept up to Chars characters (the best always), placed in piece
// order at the fact's best-ranked position. A trigram's rarity is
// log(1 + N/df) over the documents in play (every ranked fact and every
// piece fetched). Facts that are not pieces are unchanged.
func (sg *SplitGroup) pickRelevant(q relQuery, ranked []types.Fact, pieces func(parent types.FactID) []types.Fact) []types.Fact {
	type unit struct {
		split  bool
		ranked []types.Fact // in rank order
	}
	var order []types.FactID
	units := map[types.FactID]*unit{}
	for _, f := range ranked {
		p := splitParent(f)
		u, ok := units[p]
		if !ok {
			u = &unit{}
			units[p] = u
			order = append(order, p)
		}
		u.split = u.split || p != f.ID
		u.ranked = append(u.ranked, f)
	}
	all := map[types.FactID][]types.Fact{} // parent -> every piece
	for _, p := range order {
		u := units[p]
		if !u.split {
			continue
		}
		var fs []types.Fact
		if pieces != nil {
			fs = pieces(p)
		}
		have := map[types.FactID]bool{}
		for _, f := range fs {
			have[f.ID] = true
		}
		for _, f := range u.ranked {
			if !have[f.ID] {
				fs = append(fs, f)
			}
		}
		all[p] = fs
	}

	// Document frequencies of the query trigrams over the documents in play.
	qw := q.weights()
	docs := map[types.FactID]map[string]bool{}
	df := map[string]int{}
	addDoc := func(f types.Fact) {
		if _, ok := docs[f.ID]; ok {
			return
		}
		hit := map[string]bool{}
		relGrams(f.Content, func(g string) {
			if _, ok := qw[g]; ok {
				hit[g] = true
			}
		})
		docs[f.ID] = hit
		for g := range hit {
			df[g]++
		}
	}
	for _, f := range ranked {
		addDoc(f)
	}
	for _, fs := range all {
		for _, f := range fs {
			addDoc(f)
		}
	}
	n := float64(len(docs))
	rel := func(id types.FactID) float64 {
		s := 0.0
		for g := range docs[id] {
			s += qw[g] * math.Log(1+n/float64(df[g]))
		}
		return s
	}

	out := make([]types.Fact, 0, len(ranked))
	for _, p := range order {
		u := units[p]
		if !u.split {
			out = append(out, u.ranked...)
			continue
		}
		fs := all[p]
		rankScore := map[types.FactID]float64{}
		for i, f := range u.ranked {
			if _, ok := rankScore[f.ID]; !ok {
				rankScore[f.ID] = 1 / float64(i+1)
			}
		}
		rs := make([]float64, len(fs))
		best := 0.0
		for i, f := range fs {
			rs[i] = rel(f.ID)
			best = math.Max(best, rs[i])
		}
		score := make(map[types.FactID]float64, len(fs))
		for i, f := range fs {
			s := 0.0
			if best > 0 {
				s = rs[i] / best
			}
			score[f.ID] = s + sg.RankWeight*rankScore[f.ID]
		}
		byScore := append([]types.Fact(nil), fs...)
		sort.SliceStable(byScore, func(i, j int) bool {
			a, b := score[byScore[i].ID], score[byScore[j].ID]
			if a != b {
				return a > b
			}
			return splitPiece(byScore[i]) < splitPiece(byScore[j])
		})
		var kept []types.Fact
		chars := 0
		for _, f := range byScore {
			if len(kept) > 0 && chars+len(f.Content) > sg.Chars {
				continue
			}
			kept = append(kept, f)
			chars += len(f.Content)
		}
		sort.SliceStable(kept, func(i, j int) bool { return splitPiece(kept[i]) < splitPiece(kept[j]) })
		out = append(out, kept...)
	}
	return out
}
