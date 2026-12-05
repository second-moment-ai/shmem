package benchmarks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestContextTokenRatio measures the token cost of what shmem actually sends
// the reader against the whole-transcript arm it is compared with.
//
// The ratio is a headline claim, so it is measured rather than reasoned about.
// An earlier estimate priced the whole transcript from its real character
// count but priced the retrieved context as budget x MEDIAN turn length. Turn
// lengths are right-skewed (median 427 chars, mean ~997), so extrapolating a
// sum from the median understated the retrieved side ~2.3x and overstated the
// ratio from ~9x to ~23x. Both arms are therefore formatted through the SAME
// qa.FormatContext the reader sees, so numerator and denominator differ only
// in which facts were selected.
//
// Useful sanity check on any future number: the ratio tracks
// (turns in transcript) / (facts sent), so a budget of 50 against a ~491-turn
// haystack cannot be worth much more than ~10x whatever the formatting does.
//
// Retrieval only — no reader, no judge, no API spend. Set
// RETRIEVAL_METRICS_DB_CACHE to reuse the prebuilt per-question stores.
func TestContextTokenRatio(t *testing.T) {
	if os.Getenv("SHMEM_BENCH_CONTEXT_TOKENS") != "1" {
		t.Skip("set SHMEM_BENCH_CONTEXT_TOKENS=1 to measure context token ratios")
	}

	items := loadLongMemEval(t)

	tmpRoot := os.Getenv("RETRIEVAL_METRICS_DB_CACHE")
	if tmpRoot == "" {
		t.Fatal("RETRIEVAL_METRICS_DB_CACHE is required: rebuilding 500 stores to count tokens is wasteful")
	}
	requireWorkingEmbedder(t)

	// The flat budget is swept to trace the accuracy/cost curve; the per-type
	// table overrides it when SHMEM_BENCH_TYPE_BUDGETS=1.
	flatBudget := 50
	if v := os.Getenv("SHMEM_BENCH_FLAT_BUDGET"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("SHMEM_BENCH_FLAT_BUDGET=%q: want a positive integer", v)
		}
		flatBudget = n
	}
	t.Logf("Score combination: %s", scoreCombinationLabel(benchMemoryConfig().ScoreCombination))
	t.Logf("Flat budget: %d | type budgets: SHMEM_BENCH_TYPE_BUDGETS=%q",
		flatBudget, os.Getenv("SHMEM_BENCH_TYPE_BUDGETS"))

	type row struct {
		QuestionID string `json:"question_id"`
		Type       string `json:"question_type"`
		Budget     int    `json:"budget"`
		FactsSent  int    `json:"facts_sent"`
		ShmemTok   int    `json:"shmem_tokens"`
		FullTok    int    `json:"full_tokens"`
		FullFacts  int    `json:"full_facts"`
	}

	rows := make([]row, 0, len(items))
	start := time.Now()

	for i, item := range items {
		dir := filepath.Join(tmpRoot, item.QuestionID)
		if !storeAlreadyBuilt(dir) {
			t.Fatalf("no cached store for %s — build the cache with the retrieval metrics run first", item.QuestionID)
		}

		memDB, err := db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
		if err != nil {
			t.Fatalf("open cached store %s: %v", dir, err)
		}
		storeLen, err := memDB.Len()
		if err != nil {
			t.Fatalf("cached store len: %v", err)
		}
		if want := expectedFactCount(item); storeLen != want {
			memDB.Close()
			t.Fatalf("store for %s holds %d facts, expected %d — cache is stale or doubled", item.QuestionID, storeLen, want)
		}

		budget := budgetForItem(item, flatBudget)
		res, err := memDB.Recall(item.Question, budget, 0)
		if err != nil {
			memDB.Close()
			t.Fatalf("recall %s: %v", item.QuestionID, err)
		}
		memDB.Close()

		// The retrieved arm and the whole-transcript arm go through the same
		// formatter, so the comparison isolates selection, not formatting.
		shmemCtx := qa.FormatContext(res.Facts, 0)
		fullFacts := allFactsForItem(item)
		fullCtx := qa.FormatContext(fullFacts, 0)

		rows = append(rows, row{
			QuestionID: item.QuestionID,
			Type:       item.QuestionType,
			Budget:     budget,
			FactsSent:  len(res.Facts),
			ShmemTok:   types.EstimateTokens(shmemCtx),
			FullTok:    types.EstimateTokens(fullCtx),
			FullFacts:  len(fullFacts),
		})

		if (i+1)%100 == 0 {
			t.Logf("  %d/%d measured (%.0fs)", i+1, len(items), time.Since(start).Seconds())
		}
	}

	median := func(xs []float64) float64 {
		if len(xs) == 0 {
			return 0
		}
		s := append([]float64(nil), xs...)
		sort.Float64s(s)
		return s[len(s)/2]
	}

	var ratios, shmemToks, fullToks []float64
	var sumShmem, sumFull int
	byType := map[string][]float64{}
	for _, r := range rows {
		if r.ShmemTok == 0 {
			continue
		}
		ratio := float64(r.FullTok) / float64(r.ShmemTok)
		ratios = append(ratios, ratio)
		byType[r.Type] = append(byType[r.Type], ratio)
		shmemToks = append(shmemToks, float64(r.ShmemTok))
		fullToks = append(fullToks, float64(r.FullTok))
		sumShmem += r.ShmemTok
		sumFull += r.FullTok
	}

	t.Logf("questions: %d", len(rows))
	t.Logf("whole transcript : median %9.0f tok", median(fullToks))
	t.Logf("shmem context    : median %9.0f tok", median(shmemToks))
	t.Logf("ratio            : median %6.1fx   aggregate %6.1fx",
		median(ratios), float64(sumFull)/float64(sumShmem))
	t.Log("by question type (median ratio):")
	keys := make([]string, 0, len(byType))
	for k := range byType {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("  %-28s %6.1fx  (n=%d)", k, median(byType[k]), len(byType[k]))
	}

	if out := os.Getenv("SHMEM_BENCH_CONTEXT_TOKENS_OUT"); out != "" {
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", out, err)
		}
		blob, err := json.MarshalIndent(map[string]any{
			"score_combination": benchMemoryConfig().ScoreCombination,
			"type_budgets":      os.Getenv("SHMEM_BENCH_TYPE_BUDGETS"),
			"median_full":       median(fullToks),
			"median_shmem":      median(shmemToks),
			"median_ratio":      median(ratios),
			"aggregate_ratio":   float64(sumFull) / float64(sumShmem),
			"per_question":      rows,
		}, "", " ")
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := os.WriteFile(out, blob, 0o644); err != nil {
			t.Fatalf("write %s: %v", out, err)
		}
		t.Logf("wrote %s", out)
	}

	fmt.Fprintf(os.Stderr, "context-token ratio: median %.1fx aggregate %.1fx\n",
		median(ratios), float64(sumFull)/float64(sumShmem))
}
