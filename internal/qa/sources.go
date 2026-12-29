package qa

import (
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Source is a store an answer draws on beside the pipeline's own
// (AskOptions.Also).
type Source struct {
	DB *db.MemoryDB
	// Projects are the only projects of it that are searched.
	Projects []string
	// Meta replaces AskOptions.Meta for its facts.
	Meta types.MetaFilter
	// Keep says whether a fact found in it may be used (nil = all may),
	// and Prepare changes a kept fact into what the reader may see.
	Keep    FactFilter
	Prepare func(types.Fact) types.Fact
}

// recall is Recall in s for query, kept and prepared.
func (s Source) recall(query string, depth int, opts db.RecallOptions) (types.RecallResult, error) {
	opts.Projects, opts.Meta = s.Projects, s.Meta
	r, err := s.DB.Recall(query, depth, 0, opts)
	if err != nil {
		return r, err
	}
	kept := r.Facts[:0:0]
	for _, f := range r.Facts {
		if s.Keep != nil && !s.Keep(f) {
			continue
		}
		if s.Prepare != nil {
			f = s.Prepare(f)
		}
		kept = append(kept, f)
	}
	r.Facts = kept
	return r, nil
}

// pooledRecall is a recall over the pipeline's store and any sources.
type pooledRecall struct {
	types.RecallResult
	fromSource map[types.FactID]bool // facts only a Source holds
}

// recallAll is recallExpanded over the pipeline's store, pooled with a
// recall over each source. Scores from different stores don't compare, so
// the rankings are merged by place: the store's own first, then the
// sources', alternating; facts that matched nothing go last. A source that
// fails is left out, with a warning.
func (p *Pipeline) recallAll(also []Source, qe *QueryExpansion, rewrites []string, question string, depth int, opts db.RecallOptions) (pooledRecall, error) {
	own, err := p.recallExpanded(qe, rewrites, question, depth, opts)
	if err != nil || len(also) == 0 {
		return pooledRecall{RecallResult: own}, err
	}
	var rankings [][]types.Fact
	unmatched := map[types.FactID]bool{}
	for id := range own.Unmatched {
		unmatched[id] = true
	}
	for _, s := range also {
		r, err := s.recall(question, depth, opts)
		if err != nil {
			warn.Warnf("retrieval", "searching shared memory failed; answering without it: %v", err)
			continue
		}
		rankings = append(rankings, r.Facts)
		for id := range r.Unmatched {
			unmatched[id] = true
		}
	}
	out := pooledRecall{RecallResult: own, fromSource: map[types.FactID]bool{}}
	have := make(map[types.FactID]bool, len(own.Facts))
	for _, f := range own.Facts {
		have[f.ID] = true
	}
	var shared []types.Fact
	for _, f := range alternate(rankings...) {
		if !have[f.ID] {
			out.fromSource[f.ID] = true
			shared = append(shared, f)
		}
	}
	all := alternate(own.Facts, shared)
	out.Facts = make([]types.Fact, 0, len(all))
	var rest []types.Fact
	for _, f := range all {
		if unmatched[f.ID] {
			rest = append(rest, f)
		} else {
			out.Facts = append(out.Facts, f)
		}
	}
	out.Facts = append(out.Facts, rest...)
	out.Unmatched = unmatched
	return out, nil
}

// alternate merges rankings by place: every first fact, then every second,
// and so on. A fact in several is kept where it first appears.
func alternate(rankings ...[]types.Fact) []types.Fact {
	longest := 0
	for _, r := range rankings {
		longest = max(longest, len(r))
	}
	seen := map[types.FactID]bool{}
	var out []types.Fact
	for i := range longest {
		for _, r := range rankings {
			if i < len(r) && !seen[r[i].ID] {
				seen[r[i].ID] = true
				out = append(out, r[i])
			}
		}
	}
	return out
}
