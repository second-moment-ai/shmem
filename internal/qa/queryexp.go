package qa

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// QueryExpansionEnv names the environment variable the replays read to set
// Experiment.QueryExpansion (ParseQueryExpansion gives its syntax). The qa
// package never reads it itself.
const QueryExpansionEnv = "SHMEM_EXP_QUERY_EXPANSION"

// QueryExpansion rewrites the question into a few short search queries
// before retrieval. Every recall Ask makes runs once for the question and
// once for each rewrite, and the rankings are fused by weighted reciprocal
// rank: a fact scores 1/(K+rank) from the question's ranking plus
// Weight/(K+rank) from each rewrite's.
type QueryExpansion struct {
	// Weight is each rewrite ranking's fusion weight; the question's own
	// ranking weighs 1.
	Weight float64 `json:"weight"`
	// Max is the most rewrites used; 0 uses all the model wrote (at most
	// maxRewrites).
	Max int `json:"max,omitempty"`
	// K is the reciprocal-rank constant; 0 means defaultExpansionK.
	K float64 `json:"k,omitempty"`
	// Rewrites, when set, supplies the rewrites for a question (replays
	// read them from a cache). nil asks the pipeline's model with
	// QueryRewritePrompt.
	Rewrites func(question string) []string `json:"-"`
}

const (
	defaultExpansionK = 60
	maxRewrites       = 5
)

// ParseQueryExpansion reads "weight[:max[:k]]", for example "0.5", "0.3:3"
// or "0.5:0:20". An empty string is off (nil).
func ParseQueryExpansion(v string) (*QueryExpansion, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 3 {
		return nil, fmt.Errorf("query expansion %q: want weight[:max[:k]]", v)
	}
	w, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil || w <= 0 || w > 10 {
		return nil, fmt.Errorf("query expansion %q: weight must be in (0, 10]", v)
	}
	qe := &QueryExpansion{Weight: w}
	if len(parts) > 1 {
		n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || n < 0 || n > maxRewrites {
			return nil, fmt.Errorf("query expansion %q: max must be in [0, %d]", v, maxRewrites)
		}
		qe.Max = n
	}
	if len(parts) > 2 {
		k, err := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
		if err != nil || k < 1 || k > 1000 {
			return nil, fmt.Errorf("query expansion %q: k must be in [1, 1000]", v)
		}
		qe.K = k
	}
	return qe, nil
}

func (e *Experiment) queryExpansion() *QueryExpansion {
	if e == nil || e.QueryExpansion == nil || e.QueryExpansion.Weight <= 0 {
		return nil
	}
	return e.QueryExpansion
}

// QueryRewritePrompt asks a model for short search queries that would find
// the memories answering question.
func QueryRewritePrompt(question string) string {
	return `You turn a question into search queries for a memory store. The store holds short records from past work sessions: messages people wrote, notes, decisions, and output from tools and commands (file paths, identifiers, error messages, version numbers, commands run).

Write 3 to 5 short search queries, each a few words, that together would find the records answering the question. Use different words from the question and from each other: synonyms, the specific names, identifiers, or terms the question implies, and the phrasing a record or a tool's output would likely use. Keep every name, identifier, and number the question gives. Do not answer the question.

Question: ` + question + `

Reply with the queries only, one per line, no numbering or commentary.`
}

// ParseQueryRewrites reads a model's reply to QueryRewritePrompt: one query
// per non-empty line, list markers and quotes trimmed, duplicates dropped,
// at most maxRewrites.
func ParseQueryRewrites(reply string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(reply, "\n") {
		q := strings.TrimSpace(line)
		q = strings.TrimLeft(q, "-*•0123456789.) \t")
		q = strings.Trim(q, "\"'` ")
		if q == "" || len(q) > 300 {
			continue
		}
		k := strings.ToLower(q)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, q)
		if len(out) == maxRewrites {
			break
		}
	}
	return out
}

// rewritesFor returns the rewrites to search alongside question: the
// supplied ones, or the model's. A failed or unsupported call returns none,
// and Ask then searches the question alone.
func (qe *QueryExpansion) rewritesFor(l llm.LLM, question string) []string {
	var rs []string
	if qe.Rewrites != nil {
		rs = qe.Rewrites(question)
	} else if l != nil && l.CanGenerate() {
		c, err := llm.CompleteOrGenerate(l, QueryRewritePrompt(question))
		if err == nil {
			rs = ParseQueryRewrites(c.Text)
		}
	}
	norm := strings.ToLower(strings.TrimSpace(question))
	out := rs[:0:0]
	for _, r := range rs {
		if strings.ToLower(strings.TrimSpace(r)) != norm {
			out = append(out, r)
		}
	}
	if qe.Max > 0 && len(out) > qe.Max {
		out = out[:qe.Max]
	}
	return out
}

// expandedRecall runs recall for the question and each rewrite and fuses
// the rankings (QueryExpansion). The trace in opts records the question's
// own recall only. A failed rewrite recall is skipped; a failed question
// recall fails the whole.
func (p *Pipeline) expandedRecall(qe *QueryExpansion, rewrites []string, query string, maxFacts int, opts db.RecallOptions) (types.RecallResult, error) {
	base, err := p.DB.Recall(query, maxFacts, 0, opts)
	if err != nil || qe == nil || len(rewrites) == 0 {
		return base, err
	}
	k := qe.K
	if k <= 0 {
		k = defaultExpansionK
	}
	score := map[types.FactID]float64{}
	first := map[types.FactID]int{} // order of first sight, for ties
	byID := map[types.FactID]types.Fact{}
	sg := opts.Experiment != nil && opts.Experiment.SplitGroup
	add := func(facts []types.Fact, w float64) {
		var ranks []int
		if sg {
			ranks = parentRanks(facts)
		}
		for i, f := range facts {
			if _, ok := byID[f.ID]; !ok {
				byID[f.ID] = f
				first[f.ID] = len(first)
			}
			r := i + 1
			if sg {
				r = ranks[i]
			}
			score[f.ID] += w / (k + float64(r))
		}
	}
	add(base.Facts, 1)
	ro := opts
	ro.Trace = nil
	for _, q := range rewrites {
		r, err := p.DB.Recall(q, maxFacts, 0, ro)
		if err != nil {
			continue
		}
		add(r.Facts, qe.Weight)
	}
	ids := make([]types.FactID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if score[ids[i]] != score[ids[j]] {
			return score[ids[i]] > score[ids[j]]
		}
		return first[ids[i]] < first[ids[j]]
	})
	facts := make([]types.Fact, 0, len(ids))
	for _, id := range ids {
		facts = append(facts, byID[id])
	}
	n := maxFacts
	if sg {
		n = splitEntries(facts, maxFacts)
	}
	if n > 0 && len(facts) > n {
		facts = facts[:n]
	}
	base.Facts = facts
	return base, nil
}
