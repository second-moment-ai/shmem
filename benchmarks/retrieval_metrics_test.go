package benchmarks

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"
)

// Retrieval-only evaluation: how well does recall RANK the evidence, with no
// LLM and no judge anywhere in the loop.
//
// The end-to-end study answers "did the model get the answer right", which
// blends retrieval quality with reader quality and costs real money per run.
// This file isolates the retrieval half: it is free, deterministic, and runs
// the whole 500 in the time it takes the study to warm up.
//
// Why the existing lmeResult.Recall is not this metric:
//
//   - It has no k. evaluateRetrieval pulls maxFacts facts, collects the SET of
//     session IDs those facts touch, and asks whether the gold sessions are in
//     that set. At 50 facts spread over ~30 distinct sessions that asks "is the
//     answer somewhere in my top 30 of 48", which is why it reads ~0.99 and
//     says almost nothing.
//   - It never ranks sessions. LongMemEval's published retrieval numbers are
//     session-level rankings, so to compare with anyone we have to rank
//     sessions, not facts.
//
// Both definitions of recall are reported on purpose, because published
// numbers use both and they are far apart on this dataset:
//
//	recall_any@k — does ANY gold session appear in the top k
//	recall_all@k — do ALL gold sessions appear in the top k
//
// Only 176 of the 500 questions have a single gold session; 250 have two and
// 74 have three or more. So "any" is a much easier question than "all", and
// the two diverge hardest on exactly the multi-session category. Quoting one
// without saying which it is makes a system look ~10 points better than it is.
const (
	goldSessionRelevance = 1.0
)

var retrievalKs = []int{1, 3, 5, 10}

// turnKey identifies a single turn of the haystack: the gold labels are
// per-turn (has_answer), while the session ranking is per-session.
type turnKey struct {
	sessionID string
	turnIdx   int
}

// questionMetrics is the per-question outcome, kept so the aggregate can be
// recomputed or sliced by type without re-running retrieval.
type questionMetrics struct {
	QuestionID   string `json:"question_id"`
	QuestionType string `json:"question_type"`

	NumGoldSessions int `json:"num_gold_sessions"`
	NumSessions     int `json:"num_sessions"`
	NumFacts        int `json:"num_facts"`

	// Rank (1-based) of each gold session in the ranking, in gold order.
	// 0 means the session never appeared at all.
	GoldSessionRanks []int `json:"gold_session_ranks"`

	// Rank (1-based) of each gold TURN in the fact ranking. Empty when the
	// corpus carries no has_answer label for this question.
	GoldTurnRanks []int `json:"gold_turn_ranks"`

	LatencyMs float64 `json:"latency_ms"`
}

// recallAnyAt reports whether at least one gold item made the top k.
func recallAnyAt(ranks []int, k int) bool {
	for _, r := range ranks {
		if r > 0 && r <= k {
			return true
		}
	}
	return false
}

// recallAllAt reports whether every gold item made the top k. A question with
// more gold sessions than k can never satisfy this, which is correct and is
// why the "any" variant is also reported.
func recallAllAt(ranks []int, k int) bool {
	if len(ranks) == 0 {
		return false
	}
	for _, r := range ranks {
		if r <= 0 || r > k {
			return false
		}
	}
	return true
}

// ndcgAt scores the ranking quality of the gold set with binary relevance.
// The ideal ranking puts every gold item in the first positions, so IDCG sums
// over min(k, len(ranks)) positions.
func ndcgAt(ranks []int, k int) float64 {
	var dcg float64
	for _, r := range ranks {
		if r > 0 && r <= k {
			dcg += goldSessionRelevance / math.Log2(float64(r)+1)
		}
	}
	ideal := len(ranks)
	if ideal > k {
		ideal = k
	}
	var idcg float64
	for i := 1; i <= ideal; i++ {
		idcg += goldSessionRelevance / math.Log2(float64(i)+1)
	}
	if idcg == 0 {
		return 0
	}
	return dcg / idcg
}

// TestLongMemEvalRetrievalMetrics ranks sessions for every question and
// reports recall@k / NDCG@k at session and turn granularity.
//
// It needs no API key. Set LONGMEMEVAL_PATH to the _s corpus — the oracle
// corpus is meaningless here, because its haystack is pre-filtered to the
// answer sessions, so every ranking is trivially perfect.
func TestLongMemEvalRetrievalMetrics(t *testing.T) {
	items := loadLongMemEval(t)

	if limit := os.Getenv("RETRIEVAL_METRICS_LIMIT"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil {
			t.Fatalf("RETRIEVAL_METRICS_LIMIT=%q: %v", limit, err)
		}
		if n > 0 && n < len(items) {
			items = stratifiedSampleForRetrieval(items, n)
			t.Logf("RETRIEVAL_METRICS_LIMIT=%d: stratified subsample", len(items))
		}
	}

	tmpRoot, err := os.MkdirTemp("", "lme-retrieval-*")
	if err != nil {
		t.Fatalf("temp root: %v", err)
	}
	defer os.RemoveAll(tmpRoot)

	perQuestion := make([]questionMetrics, 0, len(items))
	start := time.Now()

	for i, item := range items {
		qm := evaluateRetrievalRanking(t, item, filepath.Join(tmpRoot, fmt.Sprintf("q%d", i)))
		perQuestion = append(perQuestion, qm)

		if (i+1)%100 == 0 {
			t.Logf("  %d/%d questions ranked (%.0fs)", i+1, len(items), time.Since(start).Seconds())
		}
	}

	reportRetrievalMetrics(t, perQuestion, time.Since(start))
}

// evaluateRetrievalRanking builds the question's haystack, runs one recall
// over it, and converts the fact ranking into a session ranking.
//
// maxFacts is the whole store on purpose: we want a COMPLETE ranking so that
// recall@k is defined for every k and NDCG has the full ordering. Truncating
// to a budget here would conflate "the ranker put this session low" with "the
// budget cut it off", which are different problems with different fixes.
func evaluateRetrievalRanking(t *testing.T, item longMemEvalItem, dir string) questionMetrics {
	t.Helper()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	defer os.RemoveAll(dir)

	memDB, factCount, _ := buildDBForItem(t, item, dir)
	defer memDB.Close()

	storeLen, err := memDB.Len()
	if err != nil {
		t.Fatalf("store len: %v", err)
	}

	queryStart := time.Now()
	result, err := memDB.Recall(item.Question, storeLen, 0)
	latencyMs := float64(time.Since(queryStart).Microseconds()) / 1000.0
	if err != nil {
		t.Fatalf("recall %s: %v", item.QuestionID, err)
	}

	// Gold labels. answer_session_ids is always present; has_answer is a
	// per-turn label that only some questions carry.
	goldSessions := make([]string, 0, len(item.AnswerSessionIDs))
	goldSessions = append(goldSessions, item.AnswerSessionIDs...)

	goldTurns := make(map[turnKey]bool)
	for si, sessionID := range item.HaystackSessionIDs {
		if si >= len(item.HaystackSessions) {
			break
		}
		for ti, turn := range item.HaystackSessions[si] {
			if turn.HasAnswer {
				goldTurns[turnKey{sessionID: sessionID, turnIdx: ti}] = true
			}
		}
	}

	// Session ranking by max-pooling: a session ranks as high as its single
	// best turn. RecallResult exposes no scores, but Facts is already sorted
	// best-first, so a session's first appearance in that list IS its
	// max-pooled position — no score arithmetic needed, and the ordering is
	// deterministic for free.
	var sessionOrder []string
	firstSeen := make(map[string]bool)

	goldTurnRanks := make([]int, 0, len(goldTurns))
	seenGoldTurns := make(map[turnKey]bool)

	for rank, fact := range result.Facts {
		sid := fact.Metadata["session_id"]
		if sid == "" {
			continue
		}
		if !firstSeen[sid] {
			firstSeen[sid] = true
			sessionOrder = append(sessionOrder, sid)
		}

		if len(goldTurns) > 0 {
			idx, convErr := strconv.Atoi(fact.Metadata["turn_idx"])
			if convErr == nil {
				tk := turnKey{sessionID: sid, turnIdx: idx}
				if goldTurns[tk] && !seenGoldTurns[tk] {
					seenGoldTurns[tk] = true
					goldTurnRanks = append(goldTurnRanks, rank+1)
				}
			}
		}
	}

	rankOf := make(map[string]int, len(sessionOrder))
	for i, sid := range sessionOrder {
		rankOf[sid] = i + 1
	}

	goldRanks := make([]int, 0, len(goldSessions))
	for _, sid := range goldSessions {
		goldRanks = append(goldRanks, rankOf[sid]) // 0 when absent
	}

	// Gold turns that never surfaced at all still need a slot, so that
	// recall_all over turns is not silently computed on a short slice.
	for tk := range goldTurns {
		if !seenGoldTurns[tk] {
			goldTurnRanks = append(goldTurnRanks, 0)
		}
	}
	sort.Ints(goldTurnRanks)

	return questionMetrics{
		QuestionID:       item.QuestionID,
		QuestionType:     item.QuestionType,
		NumGoldSessions:  len(goldSessions),
		NumSessions:      len(sessionOrder),
		NumFacts:         factCount,
		GoldSessionRanks: goldRanks,
		GoldTurnRanks:    goldTurnRanks,
		LatencyMs:        latencyMs,
	}
}

// stratifiedSampleForRetrieval keeps the type mix of a subsample honest. The
// corpus is grouped by question type, so a head slice is a single-category
// sample rather than a small version of the benchmark.
func stratifiedSampleForRetrieval(items []longMemEvalItem, n int) []longMemEvalItem {
	groups := make(map[string][]longMemEvalItem)
	var order []string
	for _, it := range items {
		if _, seen := groups[it.QuestionType]; !seen {
			order = append(order, it.QuestionType)
		}
		groups[it.QuestionType] = append(groups[it.QuestionType], it)
	}
	sort.Strings(order)

	var out []longMemEvalItem
	for _, qtype := range order {
		g := groups[qtype]
		take := int(math.Round(float64(n) * float64(len(g)) / float64(len(items))))
		if take < 1 {
			take = 1
		}
		if take > len(g) {
			take = len(g)
		}
		stride := float64(len(g)) / float64(take)
		for i := 0; i < take; i++ {
			out = append(out, g[int(float64(i)*stride)])
		}
	}
	return out
}

type retrievalReport struct {
	Corpus       string                        `json:"corpus"`
	NumQuestions int                           `json:"num_questions"`
	ElapsedS     float64                       `json:"elapsed_s"`
	Overall      map[string]float64            `json:"overall"`
	ByType       map[string]map[string]float64 `json:"by_type"`
	PerQuestion  []questionMetrics             `json:"per_question"`
}

func aggregate(qs []questionMetrics) map[string]float64 {
	out := make(map[string]float64)
	if len(qs) == 0 {
		return out
	}
	n := float64(len(qs))

	for _, k := range retrievalKs {
		var any, all, ndcg float64
		for _, q := range qs {
			if recallAnyAt(q.GoldSessionRanks, k) {
				any++
			}
			if recallAllAt(q.GoldSessionRanks, k) {
				all++
			}
			ndcg += ndcgAt(q.GoldSessionRanks, k)
		}
		out[fmt.Sprintf("session_recall_any@%d", k)] = any / n * 100
		out[fmt.Sprintf("session_recall_all@%d", k)] = all / n * 100
		out[fmt.Sprintf("session_ndcg@%d", k)] = ndcg / n
	}

	// Turn-level, over the questions that carry has_answer labels.
	var withTurns float64
	turnAny := make(map[int]float64)
	turnAll := make(map[int]float64)
	turnKs := []int{5, 10, 50}
	for _, q := range qs {
		if len(q.GoldTurnRanks) == 0 {
			continue
		}
		withTurns++
		for _, k := range turnKs {
			if recallAnyAt(q.GoldTurnRanks, k) {
				turnAny[k]++
			}
			if recallAllAt(q.GoldTurnRanks, k) {
				turnAll[k]++
			}
		}
	}
	if withTurns > 0 {
		for _, k := range turnKs {
			out[fmt.Sprintf("turn_recall_any@%d", k)] = turnAny[k] / withTurns * 100
			out[fmt.Sprintf("turn_recall_all@%d", k)] = turnAll[k] / withTurns * 100
		}
	}
	out["questions_with_turn_labels"] = withTurns

	// Diagnostic: where the gold sessions actually land. recall@k says whether
	// we cleared a bar; this says how far off we are when we miss, which is
	// what distinguishes "ranked slightly too low" (a budget or fusion
	// problem) from "no lexical overlap at all" (a query problem).
	var goldRanksFlat []int
	var missed, beyond10 float64
	for _, q := range qs {
		for _, r := range q.GoldSessionRanks {
			goldRanksFlat = append(goldRanksFlat, r)
			if r == 0 {
				missed++
			} else if r > 10 {
				beyond10++
			}
		}
	}
	sort.Ints(goldRanksFlat)
	if len(goldRanksFlat) > 0 {
		out["gold_session_rank_median"] = float64(goldRanksFlat[len(goldRanksFlat)/2])
		out["gold_session_rank_p90"] = float64(goldRanksFlat[int(float64(len(goldRanksFlat))*0.9)])
		out["gold_sessions_never_ranked_pct"] = missed / float64(len(goldRanksFlat)) * 100
		out["gold_sessions_beyond_10_pct"] = beyond10 / float64(len(goldRanksFlat)) * 100
	}

	var lat float64
	for _, q := range qs {
		lat += q.LatencyMs
	}
	out["avg_recall_latency_ms"] = lat / n

	return out
}

func reportRetrievalMetrics(t *testing.T, qs []questionMetrics, elapsed time.Duration) {
	t.Helper()

	overall := aggregate(qs)

	byTypeQs := make(map[string][]questionMetrics)
	for _, q := range qs {
		byTypeQs[q.QuestionType] = append(byTypeQs[q.QuestionType], q)
	}
	byType := make(map[string]map[string]float64, len(byTypeQs))
	types := make([]string, 0, len(byTypeQs))
	for qtype, group := range byTypeQs {
		byType[qtype] = aggregate(group)
		types = append(types, qtype)
	}
	sort.Strings(types)

	t.Logf("\n=== LONGMEMEVAL RETRIEVAL-ONLY METRICS (%d questions, %.0fs) ===", len(qs), elapsed.Seconds())
	t.Logf("Session ranking by max-pooled turn score. No LLM, no judge.")

	t.Logf("\n%-10s %12s %12s %10s", "k", "recall_any", "recall_all", "ndcg")
	for _, k := range retrievalKs {
		t.Logf("%-10d %11.1f%% %11.1f%% %10.3f",
			k,
			overall[fmt.Sprintf("session_recall_any@%d", k)],
			overall[fmt.Sprintf("session_recall_all@%d", k)],
			overall[fmt.Sprintf("session_ndcg@%d", k)])
	}

	if overall["questions_with_turn_labels"] > 0 {
		t.Logf("\nTurn-level (%.0f questions carry has_answer labels)", overall["questions_with_turn_labels"])
		t.Logf("%-10s %12s %12s", "k", "recall_any", "recall_all")
		for _, k := range []int{5, 10, 50} {
			t.Logf("%-10d %11.1f%% %11.1f%%", k,
				overall[fmt.Sprintf("turn_recall_any@%d", k)],
				overall[fmt.Sprintf("turn_recall_all@%d", k)])
		}
	}

	t.Logf("\nGold session rank: median %.0f, p90 %.0f | %.1f%% ranked beyond 10, %.1f%% never ranked",
		overall["gold_session_rank_median"], overall["gold_session_rank_p90"],
		overall["gold_sessions_beyond_10_pct"], overall["gold_sessions_never_ranked_pct"])
	t.Logf("Avg recall latency: %.1fms", overall["avg_recall_latency_ms"])

	t.Logf("\n%-28s %6s %11s %11s %11s", "question type", "n", "any@5", "all@5", "ndcg@5")
	for _, qtype := range types {
		m := byType[qtype]
		t.Logf("%-28s %6d %10.1f%% %10.1f%% %11.3f",
			qtype, len(byTypeQs[qtype]),
			m["session_recall_any@5"], m["session_recall_all@5"], m["session_ndcg@5"])
	}

	outDir := os.Getenv("RETRIEVAL_METRICS_OUTPUT")
	if outDir == "" {
		outDir = "results/retrieval_metrics"
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Logf("WARN: cannot create %s: %v", outDir, err)
		return
	}
	report := retrievalReport{
		Corpus:       os.Getenv("LONGMEMEVAL_PATH"),
		NumQuestions: len(qs),
		ElapsedS:     elapsed.Seconds(),
		Overall:      overall,
		ByType:       byType,
		PerQuestion:  qs,
	}
	path := filepath.Join(outDir, "baseline.json")
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Logf("WARN: marshal report: %v", err)
		return
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Logf("WARN: write %s: %v", path, err)
		return
	}
	t.Logf("\nWrote %s", path)
}
