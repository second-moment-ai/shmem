package benchmarks

// Retrieval trace for TestRetrievalReplay. REPLAY_TRACE picks how much of
// qa.AskTrace each record carries:
//
//	off      no trace; records are exactly as without one.
//	summary  (default) compact fields derived from the trace, inlined in
//	         the record (replayTraceSummary). No candidate lists.
//	full     the summary plus the whole qa.AskTrace under "trace".
//
// Every trace is taken with TopK = replayTraceTopK, larger than any replay
// store, so each recall's final ranking lists the whole store and evidence
// ranks are never truncated; reportReplay fails the run if one was.
//
// A returned fact is PADDED when the full-scan floor put it in the served
// recall's ranking: no index matched it, so its fused score is the recall's
// floor value (or, when down-weighting changed it, its pre-down-weight score
// was). Every other returned fact is RANKED.

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// replayTraceTopK caps each per-stage list in a replay trace. Replay stores
// hold at most a few hundred facts, so this never truncates.
const replayTraceTopK = 100000

// replayTraceMode reads REPLAY_TRACE: "off", "summary" (the default) or
// "full".
func replayTraceMode(t *testing.T) string {
	t.Helper()
	switch v := os.Getenv("REPLAY_TRACE"); v {
	case "":
		return "summary"
	case "off", "summary", "full":
		return v
	default:
		t.Fatalf("REPLAY_TRACE=%q: want off, summary or full", v)
		return ""
	}
}

// replayTraceSummary is the compact trace a record carries under
// REPLAY_TRACE=summary or full. Its fields are inlined in the record.
type replayTraceSummary struct {
	// Budget is the resolved fact budget and BudgetSource which input
	// supplied it ("env", "caller" or "type").
	Budget       int               `json:"budget"`
	BudgetSource string            `json:"budget_source"`
	Classify     replayClassify    `json:"classify"`
	TimeFilter   *replayTimeFilter `json:"time_filter"`
	Recalls      []replayRecall    `json:"recalls"`
	// FallbackReason is why the unfiltered recall ran ("no window",
	// "windowed error", "windowed returned 0"); "" when the windowed recall
	// was served.
	FallbackReason string `json:"fallback_reason"`
	// Drops counts the facts the keep check rejected, by reason.
	Drops            map[string]int `json:"drops"`
	ContextDropped   int            `json:"context_dropped"`
	ContextExcerpted int            `json:"context_excerpted"`

	// ReturnedKind is "ranked" or "padded" for each entry of
	// returned_turns; ReturnedRankedTurns keeps the ranked ones, in order,
	// and ReturnedPadded counts the padded ones.
	ReturnedKind        []string `json:"returned_kind"`
	ReturnedRankedTurns []string `json:"returned_ranked_turns"`
	ReturnedPadded      int      `json:"returned_padded"`

	// EvidenceRankInFinal places each gold evidence turn in the served
	// recall's final ranking.
	EvidenceRankInFinal []replayEvidenceRank `json:"evidence_rank_in_final"`

	// Experiment arms: the neighbours added behind the top facts, and a
	// window backfill (qa.AskTrace). Absent when the arm is off.
	NeighboursAdded *int                    `json:"neighbours_added,omitempty"`
	WindowBackfill  *qa.WindowBackfillTrace `json:"window_backfill,omitempty"`
}

type replayClassify struct {
	List    string `json:"list"`
	Pattern string `json:"pattern"`
	Matched string `json:"matched"`
}

type replayTimeFilter struct {
	Pattern string `json:"pattern"`
	Matched string `json:"matched"`
	Since   string `json:"since,omitempty"`
	Before  string `json:"before,omitempty"`
}

// replayRecall summarises one db.Recall that Ask ran.
type replayRecall struct {
	Label         string   `json:"label"`
	Error         string   `json:"error,omitempty"`
	Facts         int      `json:"facts"`
	FullScan      bool     `json:"full_scan"`
	StoreLen      int      `json:"store_len"`
	PerIndexLimit int      `json:"per_index_limit"`
	TemporalHint  string   `json:"temporal_hint"`
	KeywordTokens []string `json:"keyword_tokens"`
	KeywordMatch  string   `json:"keyword_match"`
	KeywordTotal  int      `json:"keyword_total"`
	// KeywordDropped are the tokens an experiment's filters removed.
	KeywordDropped []string `json:"keyword_dropped,omitempty"`
	// RecencyTotal is how many recency candidates the recall took;
	// Candidates is the size of the fused candidate pool before temporal
	// expansion (every fact some index returned, or the whole store under
	// full scan).
	RecencyTotal int     `json:"recency_total"`
	Candidates   int     `json:"candidates"`
	Floor        float64 `json:"floor"`
	FloorPadded  int     `json:"floor_padded"`
	// ExpansionNew counts temporal-expansion neighbours that were not
	// already in the ranking (and could be loaded).
	ExpansionNeighboursTotal int `json:"expansion_neighbours_total"`
	ExpansionNew             int `json:"expansion_new"`
	DroppedByWindow          int `json:"dropped_by_window"`
	DroppedByMeta            int `json:"dropped_by_meta"`
	DownweightChangedTotal   int `json:"downweight_changed_total"`
	// FinalTotal is the length of the final ranking and FinalListed how
	// many of it the trace lists; they differ only if TopK truncated it.
	FinalTotal  int `json:"final_total"`
	FinalListed int `json:"final_listed"`
	Cut         int `json:"cut"`
}

// replayEvidenceRank is one gold turn's place in the served recall's final
// ranking: its best 1-based position over the facts of that turn, and
// whether that fact was padded. Rank is null when the turn is not in the
// listed ranking.
type replayEvidenceRank struct {
	Turn   string `json:"turn"`
	Rank   *int   `json:"rank"`
	Padded bool   `json:"padded"`
}

// newReplayTrace returns the trace to pass to Ask, or nil when off.
func newReplayTrace(mode string) *qa.AskTrace {
	if mode == "off" {
		return nil
	}
	return &qa.AskTrace{TopK: replayTraceTopK}
}

// paddedSet returns the facts the full-scan floor put in a recall's
// ranking.
func paddedSet(rt *db.RecallTrace) map[types.FactID]bool {
	out := map[types.FactID]bool{}
	if rt == nil || rt.Floor == 0 || rt.FloorPadded == 0 {
		return out
	}
	for _, it := range rt.Final.Items {
		if it.Score == rt.Floor {
			out[it.ID] = true
		}
	}
	if rt.Downweight != nil {
		for _, c := range rt.Downweight.Changed {
			if c.Before == rt.Floor {
				out[c.ID] = true
			}
		}
	}
	return out
}

// summarizeReplayTrace derives the compact summary from an Ask trace.
// turnOf maps fact ids to turn keys; returned are the fact ids Ask
// returned, in order, and evidence the gold turn keys.
func summarizeReplayTrace(tr *qa.AskTrace, turnOf map[string]string, returned []string, evidence []string) *replayTraceSummary {
	s := &replayTraceSummary{
		Budget:              tr.ResolvedBudget,
		BudgetSource:        tr.BudgetSource,
		Classify:            replayClassify{List: tr.Classify.List, Pattern: tr.Classify.Pattern, Matched: tr.Classify.Matched},
		Recalls:             []replayRecall{},
		FallbackReason:      tr.FallbackReason,
		Drops:               map[string]int{},
		ContextDropped:      len(tr.ContextDropped),
		ContextExcerpted:    len(tr.ContextExcerpted),
		ReturnedKind:        []string{},
		ReturnedRankedTurns: []string{},
		EvidenceRankInFinal: []replayEvidenceRank{},
		NeighboursAdded:     tr.NeighboursAdded,
		WindowBackfill:      tr.WindowBackfill,
	}
	if tf := tr.TimeFilter; tf.PatternIndex >= 0 {
		s.TimeFilter = &replayTimeFilter{Pattern: tf.Pattern, Matched: tf.Matched}
		if !tf.Since.IsZero() {
			s.TimeFilter.Since = tf.Since.Format(time.RFC3339)
		}
		if !tf.Before.IsZero() {
			s.TimeFilter.Before = tf.Before.Format(time.RFC3339)
		}
	}
	for _, d := range tr.Drops {
		s.Drops[d.Reason]++
	}
	for _, r := range tr.Recalls {
		rs := replayRecall{Label: r.Label, Error: r.Error, Facts: r.Facts, KeywordTokens: []string{}}
		if rt := r.Trace; rt != nil {
			rs.FullScan = rt.FullScan
			rs.StoreLen = rt.StoreLen
			rs.PerIndexLimit = rt.PerIndexLimit
			rs.TemporalHint = rt.TemporalHint
			if rt.Keyword != nil {
				rs.KeywordTokens = append(rs.KeywordTokens, rt.Keyword.Tokens...)
				rs.KeywordMatch = rt.Keyword.Match
				rs.KeywordTotal = rt.Keyword.Total
				rs.KeywordDropped = rt.Keyword.DroppedTokens
			}
			if rt.Recency != nil {
				rs.RecencyTotal = rt.Recency.Total
			}
			rs.Candidates = rt.PreExpansion.Total
			rs.Floor = rt.Floor
			rs.FloorPadded = rt.FloorPadded
			if e := rt.Expansion; e != nil {
				rs.ExpansionNeighboursTotal = e.NeighboursTotal
				for _, n := range e.Neighbours {
					if !n.AlreadyRanked && !n.Missing {
						rs.ExpansionNew++
					}
				}
			}
			if rt.DroppedByWindow != nil {
				rs.DroppedByWindow = rt.DroppedByWindow.Total
			}
			if rt.DroppedByMeta != nil {
				rs.DroppedByMeta = rt.DroppedByMeta.Total
			}
			if rt.Downweight != nil {
				rs.DownweightChangedTotal = rt.Downweight.ChangedTotal
			}
			rs.FinalTotal = rt.Final.Total
			rs.FinalListed = len(rt.Final.Items)
			rs.Cut = rt.Cut
		}
		s.Recalls = append(s.Recalls, rs)
	}

	// Ask serves the last recall it ran: the windowed one when it returned
	// facts, otherwise the unfiltered one that followed it.
	var served *db.RecallTrace
	if n := len(tr.Recalls); n > 0 {
		served = tr.Recalls[n-1].Trace
	}
	padded := paddedSet(served)
	for _, id := range returned {
		if padded[types.FactID(id)] {
			s.ReturnedKind = append(s.ReturnedKind, "padded")
			s.ReturnedPadded++
			continue
		}
		s.ReturnedKind = append(s.ReturnedKind, "ranked")
		key, ok := turnOf[id]
		if !ok {
			key = "?" + id
		}
		s.ReturnedRankedTurns = append(s.ReturnedRankedTurns, key)
	}

	best := map[string]replayEvidenceRank{}
	if served != nil {
		for i, it := range served.Final.Items {
			key, ok := turnOf[string(it.ID)]
			if !ok {
				continue
			}
			if _, seen := best[key]; seen {
				continue
			}
			rank := i + 1
			best[key] = replayEvidenceRank{Turn: key, Rank: &rank, Padded: padded[it.ID]}
		}
	}
	for _, e := range evidence {
		if r, ok := best[e]; ok {
			s.EvidenceRankInFinal = append(s.EvidenceRankInFinal, r)
		} else {
			s.EvidenceRankInFinal = append(s.EvidenceRankInFinal, replayEvidenceRank{Turn: e})
		}
	}
	return s
}

// TestReplayTraceSummary checks the summary on a hand-built trace.
func TestReplayTraceSummary(t *testing.T) {
	const floor = 0.0005
	served := &db.RecallTrace{
		StoreLen: 5, FullScan: true, Floor: floor, FloorPadded: 3,
		Keyword: &db.KeywordTrace{Tokens: []string{"parquet"}, Match: `"parquet"`, Total: 2},
		Final: db.RankedTrace{Total: 5, Items: []db.ScoredID{
			{ID: "a", Score: 0.9}, {ID: "b", Score: 0.4}, {ID: "c", Score: floor},
			{ID: "d", Score: floor * 0.5}, {ID: "e", Score: floor},
		}},
		Downweight: &db.DownweightTrace{ChangedTotal: 1, Changed: []db.DownweightedFact{{ID: "d", Weight: 0.5, Before: floor, After: floor * 0.5}}},
		Expansion:  &db.ExpansionTrace{NeighboursTotal: 2, Neighbours: []db.Neighbour{{ID: "b", AlreadyRanked: true}, {ID: "x"}}},
		Cut:        3,
	}
	tr := &qa.AskTrace{
		ResolvedBudget: 3, BudgetSource: "type",
		Classify:       qa.ClassifyTrace{List: "temporal", Pattern: "p", Matched: "when"},
		TimeFilter:     qa.TimeFilterTrace{PatternIndex: -1},
		Recalls:        []qa.AskRecall{{Label: "unfiltered", Facts: 3, Trace: served}},
		FallbackReason: "no window",
		Drops:          []qa.FactDrop{{ID: "z", Reason: "prompt echo"}},
	}
	turnOf := map[string]string{"a": "t1", "b": "t2", "c": "t3", "d": "t4", "e": "t2"}
	s := summarizeReplayTrace(tr, turnOf, []string{"a", "c", "d", "b"}, []string{"t3", "t2", "t9"})

	if got, want := s.ReturnedKind, []string{"ranked", "padded", "padded", "ranked"}; !slices.Equal(got, want) {
		t.Errorf("returned_kind = %v, want %v", got, want)
	}
	if got, want := s.ReturnedRankedTurns, []string{"t1", "t2"}; !slices.Equal(got, want) {
		t.Errorf("returned_ranked_turns = %v, want %v", got, want)
	}
	if s.ReturnedPadded != 2 {
		t.Errorf("returned_padded = %d, want 2", s.ReturnedPadded)
	}
	ev := s.EvidenceRankInFinal
	if len(ev) != 3 || *ev[0].Rank != 3 || !ev[0].Padded || *ev[1].Rank != 2 || ev[1].Padded || ev[2].Rank != nil {
		t.Errorf("evidence_rank_in_final = %+v", ev)
	}
	if s.TimeFilter != nil || s.Drops["prompt echo"] != 1 || s.Recalls[0].ExpansionNew != 1 || s.Recalls[0].FinalListed != 5 {
		t.Errorf("summary = %+v", s)
	}
}
