package qa

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/rankterms"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Rerank rescores the top N facts of the fused ranking before the budget
// cut, with no model. Each fact scores
//
//	prior + BM25·bm25 − Len·length
//
// where prior is the fused ranking's own order, 1/(1 + (rank−1)/PriorScale),
// which carries everything recall knew (keyword and embedding ranks, the
// read-time weights); bm25 is BM25 of the question's words against the
// fact, with the store's stored document frequencies and average length
// (store.TermStats); and length is the log of the fact's estimated tokens
// as the reader will get them (cut to the size limit), so a long fact must
// earn the budget it takes. bm25 and length are scaled to [0, 1] within
// the list. Facts below the top N keep their order behind the rescored
// ones, and so do facts no index matched (full-scan padding), which keep
// their places: a short fact that shares no word with the question must
// not outscore a long one that does.
type Rerank struct {
	// N is how many of the top facts are rescored; recall returns at
	// least N.
	N int `json:"n"`
	// BM25 and Len are the weights of the BM25 score and the length
	// penalty, against the prior's 1.
	BM25 float64 `json:"bm25"`
	Len  float64 `json:"len"`
	// PriorScale is the rank at which the prior has halved.
	PriorScale float64 `json:"prior_scale"`
}

const (
	// rerankTokenOverhead is the formatting cost added to each fact's
	// estimated tokens in the length penalty.
	rerankTokenOverhead = 30
	bm25K1              = 1.2
	bm25B               = 0.75
)

// ParseRerank reads "n:bm25:prior_scale:len", for example
// "300:0.5:150:0.25" (the default). "off" turns the reranker off (nil); an
// empty string is the default.
func ParseRerank(v string) (*Rerank, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		d := defaultRerank
		return &d, nil
	}
	if strings.EqualFold(v, settingOff) {
		return nil, nil
	}
	f, err := parseFields(v, 4)
	if err != nil {
		return nil, fmt.Errorf("rerank %q: %v (n:bm25:prior_scale:len)", v, err)
	}
	if f[0] != math.Trunc(f[0]) || f[0] < 2 || f[0] > 5000 {
		return nil, fmt.Errorf("rerank %q: n must be an integer in [2, 5000]", v)
	}
	if f[2] <= 0 {
		return nil, fmt.Errorf("rerank %q: prior_scale must be positive", v)
	}
	return &Rerank{N: int(f[0]), BM25: f[1], PriorScale: f[2], Len: f[3]}, nil
}

// String gives the setting in ParseRerank's syntax, "off" for nil.
func (r *Rerank) String() string {
	if r == nil {
		return settingOff
	}
	return fmt.Sprintf("%d:%g:%g:%g", r.N, r.BM25, r.PriorScale, r.Len)
}

// depth is the recall depth under the setting: at least N.
func (r *Rerank) depth(d int) int {
	if r == nil {
		return d
	}
	return max(d, r.N)
}

// apply rescores the top N of facts for question and returns the new
// order. costChars caps the length the penalty counts (the size limit's
// cut; 0 counts the whole fact). Stored statistics that can't be read
// leave every word the same weight.
func (r *Rerank) apply(fs *store.FactStore, question string, facts []types.Fact, unmatched map[types.FactID]bool, costChars int, lift func(types.Fact) float64) []types.Fact {
	if r == nil || len(facts) < 2 {
		return facts
	}
	var st store.TermStats
	if fs != nil && r.BM25 > 0 {
		st, _ = fs.TermStats(rankterms.DistinctWords(question, len(question)))
	}
	return r.applyWith(st, question, facts, unmatched, costChars, lift)
}

// applyWith is apply with the store's statistics for the question's words
// already read.
func (r *Rerank) applyWith(st store.TermStats, question string, facts []types.Fact, unmatched map[types.FactID]bool, costChars int, lift func(types.Fact) float64) []types.Fact {
	if r == nil || len(facts) < 2 {
		return facts
	}
	// The places of the matched facts among the top N, and their rank.
	var places []int
	for i := 0; i < min(r.N, len(facts)); i++ {
		if !unmatched[facts[i].ID] {
			places = append(places, i)
		}
	}
	n := len(places)
	if n < 2 {
		return facts
	}
	top := make([]types.Fact, n)
	for j, i := range places {
		top[j] = facts[i]
	}

	var bm []float64
	if r.BM25 > 0 {
		qWords := rankterms.DistinctWords(question, len(question))
		raw := make([]float64, n)
		for i, f := range top {
			raw[i] = bm25(st, qWords, f.Content)
		}
		bm = minMaxScale(raw)
	}
	var ln []float64
	if r.Len > 0 {
		cost := make([]float64, n)
		for i, f := range top {
			c := len(f.Content)
			if costChars > 0 {
				c = min(c, costChars)
			}
			cost[i] = math.Log(float64(c)/3.5 + rerankTokenOverhead)
		}
		ln = minMaxScale(cost)
	}
	score := make([]float64, n)
	for i := range top {
		score[i] = 1 / (1 + float64(places[i])/r.PriorScale)
		if bm != nil {
			score[i] += r.BM25 * bm[i]
		}
		if ln != nil {
			score[i] -= r.Len * ln[i]
		}
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return score[order[a]] > score[order[b]] })
	if lift != nil {
		// The recency prior, applied to the rescored order: each fact's
		// place prior there, times its lift. Applied before rescoring,
		// in recall, it would be undone by the min-max scaled terms,
		// whose full weight a small difference between few facts swings.
		lifted := make([]float64, n)
		for j, i := range order {
			lifted[i] = lift(top[i]) / (1 + float64(places[j])/r.PriorScale)
		}
		sort.SliceStable(order, func(a, b int) bool { return lifted[order[a]] > lifted[order[b]] })
	}
	out := slices.Clone(facts)
	for j, i := range order {
		out[places[j]] = top[i]
	}
	return out
}

// bm25 scores content against the question's distinct words with the
// store's statistics. With none stored, every word weighs the same and a
// fact's length is measured against itself.
func bm25(st store.TermStats, qWords []string, content string) float64 {
	// Over the bytes the stored frequencies and average length cover.
	ws := rankterms.Words(content, rankterms.ScanChars)
	if len(ws) == 0 || len(qWords) == 0 {
		return 0
	}
	tf := make(map[string]int, len(qWords))
	for _, w := range qWords {
		tf[w] = 0
	}
	for _, w := range ws {
		if _, ok := tf[w]; ok {
			tf[w]++
		}
	}
	length := float64(len(ws))
	avg := st.AvgWords
	if avg <= 0 {
		avg = length
	}
	norm := bm25K1 * (1 - bm25B + bm25B*length/avg)
	docs := float64(st.Docs)
	var s float64
	for w, c := range tf {
		if c == 0 {
			continue
		}
		df := float64(st.DF[w])
		idf := math.Log(1 + (docs-df+0.5)/(df+0.5))
		s += idf * float64(c) * (bm25K1 + 1) / (float64(c) + norm)
	}
	return s
}

// minMaxScale scales vs to [0, 1]; all zeros when they are equal.
func minMaxScale(vs []float64) []float64 {
	out := make([]float64, len(vs))
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, v := range vs {
		lo, hi = math.Min(lo, v), math.Max(hi, v)
	}
	if hi <= lo {
		return out
	}
	for i, v := range vs {
		out[i] = (v - lo) / (hi - lo)
	}
	return out
}
