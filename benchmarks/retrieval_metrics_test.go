package benchmarks

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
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

	// RETRIEVAL_METRICS_DB_CACHE keeps the per-question stores between runs.
	// Without it every arm rebuilds from scratch, which is free for the
	// keyword index but means re-embedding the whole corpus for any arm that
	// uses the embedding index — the expensive part of a hybrid experiment.
	tmpRoot := os.Getenv("RETRIEVAL_METRICS_DB_CACHE")
	keepDBs := tmpRoot != ""
	if keepDBs {
		if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
			t.Fatalf("db cache %s: %v", tmpRoot, err)
		}
		t.Logf("Reusing per-question stores under %s", tmpRoot)
	} else {
		var err error
		tmpRoot, err = os.MkdirTemp("", "lme-retrieval-*")
		if err != nil {
			t.Fatalf("temp root: %v", err)
		}
		defer os.RemoveAll(tmpRoot)
	}

	requireWorkingEmbedder(t)

	perQuestion := make([]questionMetrics, 0, len(items))
	start := time.Now()

	for i, item := range items {
		// Key the cache by question ID, not loop index, so a different
		// subsample size cannot alias one question's store onto another's.
		qm := evaluateRetrievalRanking(t, item, filepath.Join(tmpRoot, item.QuestionID), keepDBs)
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
func evaluateRetrievalRanking(t *testing.T, item longMemEvalItem, dir string, reuse bool) questionMetrics {
	t.Helper()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if !reuse {
		defer os.RemoveAll(dir)
	}

	// A cached store already holds this question's facts (and, for a hybrid
	// arm, its vectors). Re-running buildDBForItem would insert them a second
	// time, so open the store instead.
	var memDB *db.MemoryDB
	var factCount int
	if reuse && storeAlreadyBuilt(dir) {
		var err error
		memDB, err = db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
		if err != nil {
			t.Fatalf("open cached store %s: %v", dir, err)
		}
		n, err := memDB.Len()
		if err != nil {
			t.Fatalf("cached store len: %v", err)
		}
		factCount = n
	} else {
		memDB, factCount, _ = buildDBForItem(t, item, dir)
	}
	defer memDB.Close()

	storeLen, err := memDB.Len()
	if err != nil {
		t.Fatalf("store len: %v", err)
	}
	// A store holding more facts than the question has turns means the corpus
	// was inserted on top of itself. Duplicates do not announce themselves in
	// the metrics: they shift BM25's IDF and let one turn occupy several top-k
	// slots, so an arm measured against a doubled store is quietly incomparable
	// to one measured against a clean store. Fail loudly instead.
	if want := expectedFactCount(item); storeLen != want {
		t.Fatalf("store for %s holds %d facts, expected %d — cache is stale or the corpus was inserted twice; wipe RETRIEVAL_METRICS_DB_CACHE",
			item.QuestionID, storeLen, want)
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

// embedderRunID runs the embedder preflight and returns the embedder's id for
// a run's settings, or "" when the embedding index is off. LoCoMo and BEAM
// call it at the start of a run so an arm that names an embedder cannot
// silently score as the keyword arm.
func embedderRunID(t *testing.T) string {
	t.Helper()
	requireWorkingEmbedder(t)
	if os.Getenv("SHMEM_EMBED_MODEL") == "" {
		return ""
	}
	return llm.EmbedderFromEnv().ModelID()
}

// requireWorkingEmbedder fails the run when SHMEM_EMBED_MODEL asks for a
// hybrid arm but the embedder cannot actually embed.
//
// shmem treats a broken embedder as a soft failure by design — it logs a line
// to stderr and carries on keyword-only, which is right for a memory tool and
// wrong for a benchmark. A missing API key then yields a complete, plausible,
// fast result set that is secretly the baseline arm under another name. Prove
// the embedder works before spending an hour measuring it, and record what it
// is so the arm's identity is in its own log.
func requireWorkingEmbedder(t *testing.T) {
	t.Helper()

	model := os.Getenv("SHMEM_EMBED_MODEL")
	if model == "" {
		t.Logf("Embedding index: OFF (SHMEM_EMBED_MODEL unset) — keyword/temporal only")
		return
	}

	embedder := llm.EmbedderFromEnv()
	if embedder == nil {
		t.Fatalf("SHMEM_EMBED_MODEL=%q but no embedder was constructed (provider %q) — "+
			"this arm would silently run keyword-only; see the stderr line above for the reason",
			model, llm.EmbedProviderFromEnv())
	}

	// Embed never waits for a model download; a benchmark has to.
	fetchCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if err := llm.FetchEmbedder(fetchCtx, embedder); err != nil {
		t.Fatalf("embedder %s could not fetch its model: %v", embedder.ModelID(), err)
	}

	probeStart := time.Now()
	vecs, err := embedder.Embed([]string{"shmem embedder preflight"})
	probe := time.Since(probeStart)
	if err != nil {
		t.Fatalf("embedder %s failed its preflight: %v", embedder.ModelID(), err)
	}
	if len(vecs) != 1 || len(vecs[0]) == 0 {
		t.Fatalf("embedder %s returned no usable vector on preflight", embedder.ModelID())
	}
	t.Logf("Embedding index: ON — model %s, %d dims, first embed %s (includes any model load)",
		embedder.ModelID(), len(vecs[0]), probe.Round(time.Millisecond))
}

// expectedFactCount mirrors buildDBForItem's insert loop: one fact per turn,
// over the sessions that have both a session id and a date.
func expectedFactCount(item longMemEvalItem) int {
	n := 0
	for i := range item.HaystackSessionIDs {
		if i >= len(item.HaystackSessions) || i >= len(item.HaystackDates) {
			break
		}
		n += len(item.HaystackSessions[i])
	}
	return n
}

// storeAlreadyBuilt reports whether a cached store directory holds a built
// SQLite store, as opposed to an empty directory we just created.
//
// The store is NOT at the top level: MemoryDB puts it in a subdirectory
// (<dir>/facts/shmem.db), so a non-recursive scan finds nothing, reports "not
// built" for a perfectly good cache, and silently re-inserts the whole corpus
// on top of itself. That duplication is invisible in the metrics — it just
// quietly makes every arm incomparable to every other — so walk the tree.
func storeAlreadyBuilt(dir string) bool {
	built := false
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || built {
			return nil //nolint:nilerr // a missing cache dir just means "not built"
		}
		if e.IsDir() || filepath.Ext(e.Name()) != ".db" {
			return nil
		}
		if info, ierr := e.Info(); ierr == nil && info.Size() > 0 {
			built = true
			return filepath.SkipAll
		}
		return nil
	})
	return built
}

// stratifiedSampleForRetrieval keeps the type mix of a subsample honest. The
// corpus is grouped by question type, so a head slice is a single-category
// sample rather than a small version of the benchmark.
// stratifiedSampleForRetrieval delegates to the study sampler.
//
// It used to be a second copy of the same algorithm, and the copies drifted:
// the study one was corrected to largest-remainder allocation so it returns
// exactly n, while this one kept rounding each type independently with a
// floor of 1 -- so RETRIEVAL_METRICS_LIMIT=20 quietly measured 19 questions.
// One implementation, so the next correction cannot reach only half the
// callers.
func stratifiedSampleForRetrieval(items []longMemEvalItem, n int) []longMemEvalItem {
	return stratifiedSample(items, n)
}

type retrievalReport struct {
	// Corpus is the full corpusInfo, not just a base name: the study results
	// carry a digest and these did not, so two retrieval reports could not be
	// told apart when the corpus moved under them.
	Corpus corpusInfo `json:"corpus"`
	// Subset is set when RETRIEVAL_METRICS_LIMIT narrowed the run, so a
	// partial report can never be mistaken for the full-500 baseline.
	Subset       bool                          `json:"subset,omitempty"`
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
	limited := os.Getenv("RETRIEVAL_METRICS_LIMIT") != ""
	report := retrievalReport{
		Corpus:       loadedCorpus,
		Subset:       limited,
		NumQuestions: len(qs),
		ElapsedS:     elapsed.Seconds(),
		Overall:      overall,
		ByType:       byType,
		PerQuestion:  qs,
	}

	// A limited run is not the baseline and must not be filed as one. The
	// output path was fixed at baseline.json regardless of RETRIEVAL_METRICS_
	// LIMIT, so a 20-question smoke silently replaced the committed full-500
	// report -- with a file that looks exactly like it, only wrong.
	name := "baseline.json"
	if limited {
		name = fmt.Sprintf("subset-%d.json", len(qs))
	}
	path := filepath.Join(outDir, name)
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
