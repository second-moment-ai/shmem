package benchmarks

// Fact provenance for the pooled replay (REPLAY_PROVENANCE=1, which needs
// REPLAY_TRACE=summary or full).
//
// Each scored record then carries provenance: one entry per returned fact
// and per fact of a gold evidence turn that the served recall ranked,
// saying where its place in the served recall came from:
//
//	final_rank  1-based position in the served recall's final ranking (0
//	            when absent from it).
//	score       its fused score there.
//	kw_rank     1-based position in the keyword index's hits (BM25 order;
//	            0 when not a keyword hit); kw_score its keyword score
//	            (after the user boost, when one applied).
//	user        the fact is user-written as the keyword index counts it
//	            (source user, or "[user]" in the content), whether or not
//	            it was a keyword hit.
//	rec_rank    1-based position in the recency list (0 when not in it);
//	            rec_score its recency score.
//	expansion   temporal expansion added it (it was not ranked before).
//
// This reads the served recall's trace and the facts; it changes no
// retrieval.

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

type factProv struct {
	ID        string  `json:"id"`
	Turn      string  `json:"turn"`
	Returned  bool    `json:"returned,omitempty"`
	Evidence  bool    `json:"evidence,omitempty"`
	FinalRank int     `json:"final_rank"`
	Score     float64 `json:"score"`
	KwRank    int     `json:"kw_rank,omitempty"`
	KwScore   float64 `json:"kw_score,omitempty"`
	User      bool    `json:"user,omitempty"`
	RecRank   int     `json:"rec_rank,omitempty"`
	RecScore  float64 `json:"rec_score,omitempty"`
	Expansion bool    `json:"expansion,omitempty"`
}

// provenance builds the provenance list of one question (see above).
func provenance(s *pooledStore, rt *db.RecallTrace, rec *replayRecord, scope string) []factProv {
	if rt == nil {
		return nil
	}
	type pos struct {
		rank  int
		score float64
	}
	final := map[types.FactID]pos{}
	for i, it := range rt.Final.Items {
		final[it.ID] = pos{i + 1, it.Score}
	}
	kw := map[types.FactID]pos{}
	if rt.Keyword != nil {
		for i, h := range rt.Keyword.Hits {
			kw[h.ID] = pos{i + 1, h.Score}
		}
	}
	recency := map[types.FactID]pos{}
	if rt.Recency != nil {
		for i, it := range rt.Recency.Items {
			recency[it.ID] = pos{i + 1, it.Score}
		}
	}
	expanded := map[types.FactID]bool{}
	if rt.Expansion != nil {
		for _, n := range rt.Expansion.Neighbours {
			if !n.AlreadyRanked && !n.Missing {
				expanded[n.ID] = true
			}
		}
	}
	gold := map[string]bool{}
	for _, e := range rec.EvidenceTurns {
		gold[e] = true
	}
	returned := map[string]bool{}
	var ids []string
	for _, id := range rec.FactIDs {
		if !returned[id] {
			returned[id] = true
			ids = append(ids, id)
		}
	}
	for _, it := range rt.Final.Items {
		id := string(it.ID)
		if returned[id] {
			continue
		}
		if turn, _, _ := s.display(id, rec.Benchmark, scope); gold[turn] {
			ids = append(ids, id)
		}
	}
	fids := make([]types.FactID, len(ids))
	for i, id := range ids {
		fids[i] = types.FactID(id)
	}
	user := map[types.FactID]bool{}
	if facts, err := s.db.Store.GetMany(fids); err == nil {
		for _, f := range facts {
			user[f.ID] = f.Source == types.SourceUser || strings.Contains(strings.ToLower(f.Content), "[user]")
		}
	}
	out := make([]factProv, 0, len(ids))
	for _, id := range ids {
		fid := types.FactID(id)
		turn, _, _ := s.display(id, rec.Benchmark, scope)
		p := factProv{ID: id, Turn: turn, Returned: returned[id], Evidence: gold[turn], User: user[fid], Expansion: expanded[fid]}
		if f, ok := final[fid]; ok {
			p.FinalRank, p.Score = f.rank, f.score
		}
		if k, ok := kw[fid]; ok {
			p.KwRank, p.KwScore = k.rank, k.score
		}
		if r, ok := recency[fid]; ok {
			p.RecRank, p.RecScore = r.rank, r.score
		}
		out = append(out, p)
	}
	return out
}
