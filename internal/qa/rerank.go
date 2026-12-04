package qa

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// RerankEnv names the environment variable the replays read to set
// Experiment.Rerank (ParseRerank gives its syntax). The qa package never
// reads it itself.
const RerankEnv = "SHMEM_EXP_RERANK"

// Rerank rescores the top N facts of the fused ranking before the budget
// cut, with no model calls. Each fact's score is a weighted sum of four
// features, each scaled to [0, 1] within the list:
//
//   - prior: the fused ranking's own order, 1/(1 + (rank-1)/PriorScale);
//     it carries everything the first stage knew (keyword and embedding
//     scores, read-time priors, query expansion).
//   - tri: rarity-weighted character trigram coverage. The query's
//     distinct trigrams (question and rewrites) are weighted by inverse
//     document frequency over the store, and a fact scores the share of
//     that weight it contains, so a rare identifier outweighs common
//     letter runs.
//   - bm25: BM25 of the question and rewrite words against the fact, with
//     store-wide document frequencies and average length.
//   - emb: cosine between the question's and the fact's embeddings (the
//     configured local embedder; 0 when none is configured).
//
// Facts below the top N keep their order behind the reranked ones.
type Rerank struct {
	// N is how many of the top facts are rescored; the recall depth rises
	// to at least N.
	N int `json:"n"`
	// Prior, Tri, BM25 and Emb are the feature weights.
	Prior float64 `json:"prior"`
	Tri   float64 `json:"tri"`
	BM25  float64 `json:"bm25"`
	Emb   float64 `json:"emb"`
	// PriorScale is the rank at which the prior has halved.
	PriorScale float64 `json:"prior_scale"`
	// Len is the weight of a length penalty: the log of a fact's
	// estimated reader tokens (its length cut to CostChars when that is
	// set), scaled like the features and subtracted, so a long fact must
	// earn the budget it takes.
	Len float64 `json:"len,omitempty"`
	// CostChars caps the length the penalty counts (the size limit's
	// characters; 0 counts the whole fact).
	CostChars int `json:"-"`
	// Dump, when set, receives every rescored fact's features (replays
	// use it to fit the weights offline).
	Dump func(rows []RerankRow) `json:"-"`

	// lastBuildMs is the store-statistics build time inside the last
	// apply (0 when they were cached).
	lastBuildMs float64
	// External, when set, replaces the features with given scores (an
	// outside grader's, for a replay's upper bound): a fact scores its
	// External value plus its prior, so the prior only breaks ties
	// between equal grades. Facts without a value score their prior.
	External map[types.FactID]float64 `json:"-"`
}

// RerankRow is one rescored fact's features.
type RerankRow struct {
	ID   types.FactID `json:"id"`
	Rank int          `json:"rank"`
	Tri  float64      `json:"tri"`
	// TriWin is tri over the best rerankWindow-byte passage, and Chars
	// the fact's length (both recorded for Dump only).
	TriWin float64 `json:"tri_win,omitempty"`
	Chars  int     `json:"chars,omitempty"`
	BM25   float64 `json:"bm25"`
	Emb    float64 `json:"emb"`
	Score  float64 `json:"score"`
}

const (
	defaultRerankPriorScale = 50
	// rerankScanChars caps how much of a fact the store-wide statistics
	// read, so building them stays linear in a bounded size.
	rerankScanChars = 8000
	// rerankFactChars caps how much of a candidate the features read.
	rerankFactChars = 64000
	// rerankEmbedChars caps the text embedded per candidate.
	rerankEmbedChars = 2000
	// rerankTokenOverhead is the formatting cost added to each fact's
	// estimated tokens in the length penalty.
	rerankTokenOverhead = 30
	bm25K1              = 1.2
	bm25B               = 0.75
)

// ParseRerank reads "n:prior:tri:bm25:emb[:prior_scale[:len]]", for example
// "400:1:1:0:0" or "400:1:0.5:0.5:0.2:50". An empty string is off (nil).
func ParseRerank(v string) (*Rerank, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) < 5 || len(parts) > 7 {
		return nil, fmt.Errorf("rerank %q: want n:prior:tri:bm25:emb[:prior_scale[:len]]", v)
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n < 2 || n > 5000 {
		return nil, fmt.Errorf("rerank %q: n must be in [2, 5000]", v)
	}
	var w [6]float64
	w[4] = defaultRerankPriorScale
	for i, p := range parts[1:] {
		x, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || x < 0 || (i != 4 && x > 100) || x > 10000 {
			return nil, fmt.Errorf("rerank %q: weights must be in [0, 100] and prior_scale in (0, 10000]", v)
		}
		w[i] = x
	}
	if w[4] <= 0 {
		return nil, fmt.Errorf("rerank %q: prior_scale must be positive", v)
	}
	if w[0]+w[1]+w[2]+w[3] == 0 {
		return nil, fmt.Errorf("rerank %q: at least one weight must be positive", v)
	}
	return &Rerank{N: n, Prior: w[0], Tri: w[1], BM25: w[2], Emb: w[3], PriorScale: w[4], Len: w[5]}, nil
}

func (e *Experiment) rerank() *Rerank {
	if e == nil || e.Rerank == nil || e.Rerank.N <= 0 {
		return nil
	}
	return e.Rerank
}

// recallDepth is the recall depth under the setting: at least N.
func (r *Rerank) recallDepth(depth int) int {
	if r == nil {
		return depth
	}
	return max(depth, r.N)
}

// apply rescores the top N of facts for question and its rewrites and
// returns the new order (the facts below N follow unchanged).
func (r *Rerank) apply(fs *store.FactStore, emb llm.Embedder, question string, rewrites []string, facts []types.Fact) []types.Fact {
	if r == nil || len(facts) < 2 {
		return facts
	}
	n := min(r.N, len(facts))
	top := facts[:n]
	st, buildMs := rerankStatsFor(fs)
	r.lastBuildMs = buildMs

	query := strings.Join(append([]string{question}, rewrites...), "\n")
	qTri := distinctTrigrams(query, len(query))
	var triTotal float64
	triW := make(map[uint32]float64, len(qTri))
	for _, g := range qTri {
		w := st.triIDF(g)
		triW[g] = w
		triTotal += w
	}
	qWords := distinctWords(query, len(query))

	rows := make([]RerankRow, n)
	for i, f := range top {
		rows[i] = RerankRow{ID: f.ID, Rank: i + 1}
		if r.Tri > 0 || r.Dump != nil {
			if triTotal > 0 {
				var got float64
				for _, g := range distinctTrigrams(f.Content, rerankFactChars) {
					got += triW[g]
				}
				rows[i].Tri = got / triTotal
				if r.Dump != nil {
					rows[i].TriWin = bestWindowCoverage(f.Content, triW) / triTotal
				}
			}
			rows[i].Chars = len(f.Content)
		}
		if r.BM25 > 0 || r.Dump != nil {
			rows[i].BM25 = st.bm25(qWords, f.Content)
		}
	}
	if emb != nil && (r.Emb > 0 || r.Dump != nil) {
		texts := make([]string, 0, n+1)
		texts = append(texts, question)
		for _, f := range top {
			texts = append(texts, truncateUTF8(f.Content, rerankEmbedChars))
		}
		if vecs, err := emb.Embed(texts); err == nil && len(vecs) == n+1 {
			for i := range rows {
				rows[i].Emb = cosine(vecs[0], vecs[i+1])
			}
		}
	}

	tri := minMax(rows, func(x RerankRow) float64 { return x.Tri })
	bm := minMax(rows, func(x RerankRow) float64 { return x.BM25 })
	em := minMax(rows, func(x RerankRow) float64 { return x.Emb })
	var ln []float64
	if r.Len > 0 {
		cost := make([]float64, n)
		for i, f := range top {
			c := len(f.Content)
			if r.CostChars > 0 {
				c = min(c, r.CostChars)
			}
			cost[i] = math.Log(float64(c)/3.5 + rerankTokenOverhead)
		}
		ln = minMaxOf(cost)
	}
	for i := range rows {
		prior := 1 / (1 + float64(rows[i].Rank-1)/r.PriorScale)
		rows[i].Score = r.Prior*prior + r.Tri*tri[i] + r.BM25*bm[i] + r.Emb*em[i]
		if ln != nil {
			rows[i].Score -= r.Len * ln[i]
		}
		if r.External != nil {
			rows[i].Score = r.External[rows[i].ID] + prior
		}
	}
	if r.Dump != nil {
		r.Dump(append([]RerankRow(nil), rows...))
	}
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return rows[order[a]].Score > rows[order[b]].Score })
	out := make([]types.Fact, 0, len(facts))
	for _, i := range order {
		out = append(out, top[i])
	}
	return append(out, facts[n:]...)
}

func minMax(rows []RerankRow, get func(RerankRow) float64) []float64 {
	vs := make([]float64, len(rows))
	for i, x := range rows {
		vs[i] = get(x)
	}
	return minMaxOf(vs)
}

// minMaxOf scales vs to [0, 1]; all zeros when they are equal.
func minMaxOf(vs []float64) []float64 {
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

func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// distinctTrigrams returns the distinct byte trigrams of the first limit
// bytes of s, lowercased with whitespace runs folded to one space, packed
// into uint32s. Trigrams of whitespace alone are skipped.
func distinctTrigrams(s string, limit int) []uint32 {
	s = strings.ToLower(truncateUTF8(s, limit))
	b := make([]byte, 0, len(s))
	space := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			if !space {
				b = append(b, ' ')
			}
			space = true
			continue
		}
		b = append(b, c)
		space = false
	}
	if len(b) < 3 {
		return nil
	}
	gs := make([]uint32, 0, len(b)-2)
	for i := 0; i+3 <= len(b); i++ {
		if b[i] == ' ' && b[i+1] == ' ' {
			continue
		}
		gs = append(gs, uint32(b[i])<<16|uint32(b[i+1])<<8|uint32(b[i+2]))
	}
	sort.Slice(gs, func(i, j int) bool { return gs[i] < gs[j] })
	out := gs[:0]
	for i, g := range gs {
		if i == 0 || g != gs[i-1] {
			out = append(out, g)
		}
	}
	return out
}

// words splits the first limit bytes of s into lowercased runs of letters
// and digits.
func words(s string, limit int) []string {
	return strings.FieldsFunc(strings.ToLower(truncateUTF8(s, limit)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func distinctWords(s string, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range words(s, limit) {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

func wordHash(w string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(w); i++ {
		h ^= uint64(w[i])
		h *= 1099511628211
	}
	return h
}

// rerankStats holds store-wide document frequencies for trigrams and
// words, and the average document length in words.
type rerankStats struct {
	docs    float64
	triDF   map[uint32]uint32
	wordDF  map[uint64]uint32
	avgLen  float64
	builtAt int64 // the store's max row id when built
}

func (st *rerankStats) idf(df uint32) float64 {
	d := float64(df)
	return math.Log(1 + (st.docs-d+0.5)/(d+0.5))
}

func (st *rerankStats) triIDF(g uint32) float64 { return st.idf(st.triDF[g]) }

func (st *rerankStats) bm25(qWords []string, content string) float64 {
	ws := words(content, rerankFactChars)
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
	avg := st.avgLen
	if avg <= 0 {
		avg = float64(len(ws))
	}
	norm := bm25K1 * (1 - bm25B + bm25B*float64(len(ws))/avg)
	var s float64
	for w, c := range tf {
		if c == 0 {
			continue
		}
		s += st.idf(st.wordDF[wordHash(w)]) * float64(c) * (bm25K1 + 1) / (float64(c) + norm)
	}
	return s
}

// rerankStatsStores bounds how many stores' statistics stay cached.
const rerankStatsStores = 4

var (
	rerankStatsMu    sync.Mutex
	rerankStatsCache = map[string]*rerankStats{}
)

// rerankStatsFor returns the store's statistics, built on first use and
// rebuilt when facts have been added since. They are cached by the store's
// file and newest row, so reopening an unchanged store reuses them. Nil
// stores and read errors give empty statistics (every IDF equal).
func rerankStatsFor(fs *store.FactStore) (st *rerankStats, buildMs float64) {
	empty := &rerankStats{}
	if fs == nil {
		return empty, 0
	}
	rerankStatsMu.Lock()
	defer rerankStatsMu.Unlock()
	maxID, err := fs.MaxRowID()
	if err != nil {
		return empty, 0
	}
	key := fmt.Sprintf("%s\x00%d", fs.Path(), maxID)
	if st, ok := rerankStatsCache[key]; ok {
		return st, 0
	}
	t0 := time.Now()
	facts, err := fs.All()
	if err != nil {
		return empty, 0
	}
	st = buildRerankStats(facts)
	st.builtAt = maxID
	if len(rerankStatsCache) >= rerankStatsStores {
		for k := range rerankStatsCache {
			delete(rerankStatsCache, k)
			break
		}
	}
	rerankStatsCache[key] = st
	return st, float64(time.Since(t0).Microseconds()) / 1000.0
}

func buildRerankStats(facts []types.Fact) *rerankStats {
	st := &rerankStats{triDF: map[uint32]uint32{}, wordDF: map[uint64]uint32{}, docs: float64(len(facts))}
	var total float64
	for _, f := range facts {
		for _, g := range distinctTrigrams(f.Content, rerankScanChars) {
			st.triDF[g]++
		}
		ws := words(f.Content, rerankScanChars)
		total += float64(len(ws))
		seen := make(map[uint64]bool, len(ws))
		for _, w := range ws {
			h := wordHash(w)
			if !seen[h] {
				seen[h] = true
				st.wordDF[h]++
			}
		}
	}
	if len(facts) > 0 {
		st.avgLen = total / float64(len(facts))
	}
	return st
}

// rerankTimed applies the rerank and returns the milliseconds it took and,
// of them, the store-statistics build.
func (r *Rerank) rerankTimed(fs *store.FactStore, emb llm.Embedder, question string, rewrites []string, facts []types.Fact) ([]types.Fact, float64, float64) {
	t := time.Now()
	out := r.apply(fs, emb, question, rewrites, facts)
	return out, float64(time.Since(t).Microseconds()) / 1000.0, r.lastBuildMs
}

// rerankWindow is the passage size bestWindowCoverage scores.
const rerankWindow = 700

// bestWindowCoverage is the largest weight of query trigrams one passage
// of rerankWindow bytes (stepping by half that) holds.
func bestWindowCoverage(content string, w map[uint32]float64) float64 {
	content = truncateUTF8(content, rerankFactChars)
	var best float64
	for start := 0; ; start += rerankWindow / 2 {
		end := min(len(content), start+rerankWindow)
		var got float64
		for _, g := range distinctTrigrams(content[start:end], rerankWindow) {
			got += w[g]
		}
		best = max(best, got)
		if end == len(content) {
			return best
		}
	}
}
