// Package benchmarks provides evaluation benchmarks for shmem-go.
//
// Run with: go test -v -timeout 300s ./benchmarks/ -run TestLOCOMO
package benchmarks

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// --- LOCOMO data structures ---

type locomoDataset []locomoConversation

type locomoConversation struct {
	Conversation map[string]interface{} `json:"conversation"`
	QA           []locomoQA             `json:"qa"`
}

type locomoQA struct {
	Question string      `json:"question"`
	Answer   interface{} `json:"answer"` // string or number
	Category int         `json:"category"`
	Evidence []string    `json:"evidence"`
}

type locomoTurn struct {
	Speaker string `json:"speaker"`
	DiaID   string `json:"dia_id"`
	Text    string `json:"text"`
}

// --- Eval types ---

type evalQuery struct {
	Query            string
	Category         string
	ExpectedKeywords []string
	FullAnswer       string
}

type evalResult struct {
	Query         string
	Category      string
	Expected      []string
	Found         []string
	FactsReturned int
	LatencyMs     float64
}

func (r evalResult) isHit() bool {
	return len(r.Found) == len(r.Expected) && len(r.Expected) > 0
}

func (r evalResult) isPartial() bool {
	return len(r.Found) > 0 && len(r.Found) < len(r.Expected)
}

// --- LOCOMO loader ---

var dateTimeRe = regexp.MustCompile(`(\d{1,2}):(\d{2})\s*(am|pm)\s*on\s*(\d{1,2})\s*(\w+),?\s*(\d{4})`)

var monthNames = map[string]time.Month{
	"January": time.January, "February": time.February, "March": time.March,
	"April": time.April, "May": time.May, "June": time.June,
	"July": time.July, "August": time.August, "September": time.September,
	"October": time.October, "November": time.November, "December": time.December,
}

func parseLocomoDateTime(s string) time.Time {
	m := dateTimeRe.FindStringSubmatch(s)
	if m == nil {
		return time.Now()
	}
	hour := atoi(m[1])
	minute := atoi(m[2])
	ampm := m[3]
	day := atoi(m[4])
	monthStr := m[5]
	year := atoi(m[6])

	if ampm == "pm" && hour != 12 {
		hour += 12
	} else if ampm == "am" && hour == 12 {
		hour = 0
	}

	month := monthNames[monthStr]
	return time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c >= '0' && c <= '9' {
			n = n*10 + int(c-'0')
		}
	}
	return n
}

// locomoFactID is the ID of the n-th fact loaded from conversation convIdx
// (counting from 0 across its sessions). It is the same on every load:
// retrieval breaks ranking ties by fact ID, so random IDs would make two
// runs over the same corpus rank tied facts differently, and which way the
// ties fall moves evidence recall by a few tenths of a point.
func locomoFactID(convIdx, n int) types.FactID {
	name := fmt.Sprintf("locomo-c%d-%d", convIdx, n)
	return types.FactID(uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
}

// loadLocomoFacts turns a conversation into one fact per turn, with
// deterministic IDs (see locomoFactID).
func loadLocomoFacts(conv map[string]interface{}, convIdx int) []types.Fact {
	var facts []types.Fact

	for i := 1; i <= 100; i++ {
		sessionKey := fmt.Sprintf("session_%d", i)
		dateKey := fmt.Sprintf("session_%d_date_time", i)

		sessionData, ok := conv[sessionKey]
		if !ok {
			break
		}

		// Parse session date
		dateStr, _ := conv[dateKey].(string)
		sessionTime := parseLocomoDateTime(dateStr)

		// Parse turns
		turnsRaw, ok := sessionData.([]interface{})
		if !ok {
			continue
		}

		// Format date prefix matching Python: "[08 May 2023] "
		datePrefix := ""
		if !sessionTime.IsZero() {
			datePrefix = fmt.Sprintf("[%02d %s %d] ",
				sessionTime.Day(), sessionTime.Month().String(), sessionTime.Year())
		}

		for turnIdx, turnRaw := range turnsRaw {
			turnMap, ok := turnRaw.(map[string]interface{})
			if !ok {
				continue
			}

			speaker, _ := turnMap["speaker"].(string)
			text, _ := turnMap["text"].(string)
			diaID, _ := turnMap["dia_id"].(string)

			if text == "" {
				continue
			}

			ts := sessionTime.Add(time.Duration(turnIdx) * time.Minute)
			source := types.SourceUser
			if turnIdx%2 == 1 {
				source = types.SourceLLM
			}

			// Include date prefix for temporal context (matches Python loader)
			fact := types.Fact{
				ID:        locomoFactID(convIdx, len(facts)),
				Content:   fmt.Sprintf("%s%s: %s", datePrefix, speaker, text),
				Source:    source,
				Timestamp: ts,
				Metadata: map[string]string{
					"conversation_idx": fmt.Sprintf("%d", convIdx),
					"session_idx":      fmt.Sprintf("%d", i),
					"turn_idx":         fmt.Sprintf("%d", turnIdx),
					"dia_id":           diaID,
					"speaker":          speaker,
				},
			}
			facts = append(facts, fact)
		}
	}
	return facts
}

func loadLocomoQueries(qas []locomoQA) []evalQuery {
	// These labels do not match the dataset's numbering (1 multi-hop,
	// 2 temporal, 3 open-domain, 4 single-hop; see benchmarks/README.md).
	// They are kept because published result tables use them.
	categoryNames := map[int]string{
		1: "single_hop",
		2: "temporal",
		3: "multi_hop",
		4: "open_domain",
		5: "adversarial",
	}

	var queries []evalQuery
	for _, qa := range qas {
		cat := categoryNames[qa.Category]
		if cat == "" {
			cat = "unknown"
		}

		// Match Python: string answers get keyword extraction,
		// numeric answers use the raw string as the sole keyword
		var answer string
		var keywords []string
		switch v := qa.Answer.(type) {
		case string:
			answer = v
			keywords = extractAnswerKeywords(answer)
		case float64:
			answer = fmt.Sprintf("%g", v)
			keywords = []string{answer}
		}

		queries = append(queries, evalQuery{
			Query:            qa.Question,
			Category:         cat,
			ExpectedKeywords: keywords,
			FullAnswer:       answer,
		})
	}
	return queries
}

func extractAnswerKeywords(answer string) []string {
	// Match Python locomo.py: split, strip punctuation, keep words > 3 chars,
	// then filter to capitalized/digit/long words, limit 5
	words := strings.Fields(answer)
	var keywords []string
	for _, w := range words {
		if len(w) <= 3 {
			continue
		}
		// Strip punctuation (matches Python's strip(".,!?\"'"))
		w = strings.Trim(w, ".,!?\"'")
		if w == "" {
			continue
		}
		// Keep if: first char uppercase, first char digit, or len > 4
		first := w[0]
		if (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9') || len(w) > 4 {
			keywords = append(keywords, w)
		}
	}
	if len(keywords) > 5 {
		keywords = keywords[:5]
	}
	return keywords
}

// --- Benchmark runner ---

func runAccuracyBenchmark(t *testing.T, memDB *db.MemoryDB, queries []evalQuery, maxFacts int) {
	var results []evalResult

	for _, q := range queries {
		t0 := time.Now()
		recallResult, err := memDB.Recall(q.Query, maxFacts, 0)
		latency := float64(time.Since(t0).Microseconds()) / 1000.0

		if err != nil {
			t.Logf("  WARN: recall error for %q: %v", q.Query, err)
			continue
		}

		// Check which keywords appear in returned facts
		allContent := ""
		for _, f := range recallResult.Facts {
			allContent += " " + strings.ToLower(f.Content)
		}

		var found []string
		for _, kw := range q.ExpectedKeywords {
			if strings.Contains(allContent, strings.ToLower(kw)) {
				found = append(found, kw)
			}
		}

		results = append(results, evalResult{
			Query:         q.Query,
			Category:      q.Category,
			Expected:      q.ExpectedKeywords,
			Found:         found,
			FactsReturned: len(recallResult.Facts),
			LatencyMs:     latency,
		})
	}

	// Aggregate
	hits, partials, misses := 0, 0, 0
	var totalLatency float64
	catResults := make(map[string][]evalResult)

	for _, r := range results {
		totalLatency += r.LatencyMs
		catResults[r.Category] = append(catResults[r.Category], r)

		if r.isHit() {
			hits++
		} else if r.isPartial() {
			partials++
		} else {
			misses++
		}
	}

	total := len(results)
	exactAcc := float64(hits) / float64(total) * 100
	partialAcc := float64(hits+partials) / float64(total) * 100
	avgLatency := totalLatency / float64(total)

	t.Logf("\n=== ACCURACY RESULTS ===")
	t.Logf("Total queries: %d", total)
	t.Logf("Exact accuracy:   %.1f%% (%d/%d)", exactAcc, hits, total)
	t.Logf("Partial accuracy: %.1f%% (%d/%d)", partialAcc, hits+partials, total)
	t.Logf("Misses:           %d", misses)
	t.Logf("Avg latency:      %.1fms", avgLatency)

	// Per-category breakdown
	t.Logf("\n--- Per-category ---")
	categories := make([]string, 0, len(catResults))
	for cat := range catResults {
		categories = append(categories, cat)
	}
	sort.Strings(categories)

	for _, cat := range categories {
		cr := catResults[cat]
		catHits, catPartials := 0, 0
		var catLatency float64
		for _, r := range cr {
			catLatency += r.LatencyMs
			if r.isHit() {
				catHits++
			} else if r.isPartial() {
				catPartials++
			}
		}
		catExact := float64(catHits) / float64(len(cr)) * 100
		catPartialAcc := float64(catHits+catPartials) / float64(len(cr)) * 100
		t.Logf("  %-15s: exact=%.1f%% partial=%.1f%% n=%d avg_latency=%.1fms",
			cat, catExact, catPartialAcc, len(cr), catLatency/float64(len(cr)))
	}
}

// --- Tests ---

func TestLOCOMOBenchmark(t *testing.T) {
	locomoPath := os.Getenv("LOCOMO_PATH")
	if locomoPath == "" {
		// Default locations
		candidates := []string{
			"./locomo10.json",
			"../locomo10.json",
		}
		for _, p := range candidates {
			if _, err := os.Stat(p); err == nil {
				locomoPath = p
				break
			}
		}
	}

	if locomoPath == "" {
		t.Skip("LOCOMO dataset not found. Set LOCOMO_PATH or place locomo10.json in repo root.")
	}

	data, err := os.ReadFile(locomoPath)
	if err != nil {
		t.Fatalf("Read LOCOMO: %v", err)
	}

	var dataset locomoDataset
	if err := json.Unmarshal(data, &dataset); err != nil {
		t.Fatalf("Parse LOCOMO: %v", err)
	}

	// Load all conversations
	var allFacts []types.Fact
	var allQueries []evalQuery
	for i, conv := range dataset {
		facts := loadLocomoFacts(conv.Conversation, i)
		queries := loadLocomoQueries(conv.QA)
		allFacts = append(allFacts, facts...)
		allQueries = append(allQueries, queries...)
	}

	t.Logf("Loaded %d conversations: %d facts, %d queries", len(dataset), len(allFacts), len(allQueries))

	// Create MemoryDB
	tmp := t.TempDir()
	config := db.DefaultMemoryConfig()
	config.FullScanThreshold = 10000

	memDB, err := db.NewMemoryDB(tmp, llm.NewMockLLM(), config)
	if err != nil {
		t.Fatalf("Create MemoryDB: %v", err)
	}
	defer memDB.Close()

	// Benchmark: batch insert via InsertBatch (single SQLite transaction + index updates)
	t.Logf("\n=== BATCH INSERT ===")
	insertStart := time.Now()
	if _, err := memDB.InsertBatch(allFacts); err != nil {
		t.Fatalf("Batch insert: %v", err)
	}
	insertDuration := time.Since(insertStart)
	t.Logf("Insert %d facts: %.1fs (%.0f facts/sec)", len(allFacts),
		insertDuration.Seconds(), float64(len(allFacts))/insertDuration.Seconds())

	// Benchmark: incremental insert
	t.Logf("\n=== INCREMENTAL INSERT (100 facts) ===")
	var incrTimes []float64
	for i := 0; i < 100; i++ {
		fact := types.Fact{
			ID:        types.NewFactID(),
			Content:   fmt.Sprintf("Benchmark fact number %d with some additional content for realism", i),
			Source:    types.SourceUser,
			Timestamp: time.Now(),
			Metadata:  map[string]string{},
		}
		t0 := time.Now()
		_, err := memDB.Insert(fact.Content, fact.Source, fact.Timestamp, nil)
		incrTimes = append(incrTimes, float64(time.Since(t0).Microseconds())/1000.0)
		if err != nil {
			t.Fatalf("Incremental insert: %v", err)
		}
	}
	sort.Float64s(incrTimes)
	p50 := incrTimes[len(incrTimes)/2]
	p95 := incrTimes[int(float64(len(incrTimes))*0.95)]
	p99 := incrTimes[int(float64(len(incrTimes))*0.99)]
	t.Logf("Incremental insert latency: p50=%.1fms p95=%.1fms p99=%.1fms", p50, p95, p99)

	// Benchmark: recall latency
	t.Logf("\n=== RECALL LATENCY (first 100 queries) ===")
	numTestQueries := 100
	if numTestQueries > len(allQueries) {
		numTestQueries = len(allQueries)
	}
	var recallTimes []float64
	for i := 0; i < numTestQueries; i++ {
		t0 := time.Now()
		_, err := memDB.Recall(allQueries[i].Query, 50, 0)
		recallTimes = append(recallTimes, float64(time.Since(t0).Microseconds())/1000.0)
		if err != nil {
			t.Logf("  WARN: recall error: %v", err)
		}
	}
	sort.Float64s(recallTimes)
	rp50 := recallTimes[len(recallTimes)/2]
	rp95 := recallTimes[int(float64(len(recallTimes))*0.95)]
	rp99 := recallTimes[int(math.Min(float64(len(recallTimes))*0.99, float64(len(recallTimes)-1)))]
	var totalRecall float64
	for _, t := range recallTimes {
		totalRecall += t
	}
	t.Logf("Recall latency (%d queries): avg=%.1fms p50=%.1fms p95=%.1fms p99=%.1fms",
		numTestQueries, totalRecall/float64(numTestQueries), rp50, rp95, rp99)

	// Run full accuracy benchmark
	t.Logf("\n=== ACCURACY BENCHMARK (all %d queries) ===", len(allQueries))
	runAccuracyBenchmark(t, memDB, allQueries, 50)
}

// --- LoCoMo QA Benchmark (full pipeline with LLM judge) ---

// locomoQAResult holds a single QA evaluation result for JSON output.
type locomoQAResult struct {
	ConversationIdx int     `json:"conversation_idx"`
	Question        string  `json:"question"`
	Category        string  `json:"category"`
	GroundTruth     string  `json:"ground_truth"`
	GeneratedAnswer string  `json:"generated_answer"`
	Correct         bool    `json:"correct"`
	Explanation     string  `json:"explanation"`
	QALatencyMs     float64 `json:"qa_latency_ms"`
	JudgeLatencyMs  float64 `json:"judge_latency_ms"`
	NumFacts        int     `json:"num_facts"`
	ContextChars    int     `json:"context_chars,omitempty"`
}

// locomoQAOutput is the JSON output format for benchmark results.
type locomoQAOutput struct {
	Benchmark       string                    `json:"benchmark"`
	Provider        string                    `json:"provider"`
	QAModel         string                    `json:"qa_model"`
	JudgeModel      string                    `json:"judge_model"`
	Retrieval       string                    `json:"retrieval,omitempty"`
	MaxTokens       int                       `json:"max_tokens,omitempty"`
	Timestamp       string                    `json:"timestamp"`
	TotalFacts      int                       `json:"total_facts"`
	TotalQuestions  int                       `json:"total_questions"`
	OverallAccuracy float64                   `json:"overall_accuracy"`
	ByCategory      map[string]categoryResult `json:"by_category"`
	PerQuestion     []locomoQAResult          `json:"per_question"`
	TotalTimeS      float64                   `json:"total_time_s"`
	Competitors     map[string]float64        `json:"competitors"`
}

type categoryResult struct {
	Count    int     `json:"count"`
	Correct  int     `json:"correct"`
	Accuracy float64 `json:"accuracy"`
}

// TestLoCoMoBenchmark runs the full LoCoMo QA benchmark with LLM judge.
//
// Usage:
//
//	set -a && source .env && set +a
//	SHMEM_QA_PROVIDER=openrouter SHMEM_QA_MODEL=google/gemini-3.8-flash \
//	  go test -v -run TestLoCoMoBenchmark -timeout 0 ./benchmarks/
//
// SHMEM_BENCH_RETRIEVAL picks how facts are chosen, as in the LongMemEval
// harness. direct (the default) calls db.Recall with every fact for a
// conversation under 1,000 facts, and 50 otherwise. pipeline and
// pipeline-own-budget ask through qa.Pipeline.Ask, at 50 facts or at the
// pipeline's own budget. LOCOMO_MAX_TOKENS sets the answer model's output
// budget (default 2048).
func TestLoCoMoBenchmark(t *testing.T) {
	// Skip unless QA provider is configured
	qaProvider := os.Getenv("SHMEM_QA_PROVIDER")
	if qaProvider == "" {
		t.Skip("SHMEM_QA_PROVIDER not set. Required for LoCoMo QA benchmark.")
	}

	qaModel := os.Getenv("SHMEM_QA_MODEL")
	if qaModel == "" {
		qaModel = "google/gemini-3.8-flash"
	}

	// Judge uses same provider/model unless overridden
	judgeProvider := os.Getenv("SHMEM_TEST_JUDGE_PROVIDER")
	if judgeProvider == "" {
		judgeProvider = qaProvider
	}
	judgeModel := os.Getenv("SHMEM_TEST_JUDGE_MODEL")
	if judgeModel == "" {
		judgeModel = qaModel
	}

	// Max conversations (default: all 10)
	maxConvs := 10
	if v := os.Getenv("LOCOMO_MAX_CONVERSATIONS"); v != "" {
		maxConvs = atoi(v)
	}

	// Output path
	outputPath := os.Getenv("LOCOMO_OUTPUT")
	if outputPath == "" {
		outputPath = "results/benchmarks/locomo_gemini_flash.json"
	}

	t.Logf("LoCoMo QA Benchmark")
	t.Logf("  QA provider: %s, model: %s", qaProvider, qaModel)
	t.Logf("  Judge provider: %s, model: %s", judgeProvider, judgeModel)
	t.Logf("  Max conversations: %d", maxConvs)
	t.Logf("  Output: %s", outputPath)

	// Create QA LLM
	maxTokens := 2048
	if v := os.Getenv("LOCOMO_MAX_TOKENS"); v != "" {
		maxTokens = atoi(v)
	}
	retrieval := retrievalMode()
	t.Logf("  Retrieval: %s, output budget: %d tokens", retrieval, maxTokens)
	qaLLM, err := llm.NewLLM(llm.ProviderConfig{
		Provider:  qaProvider,
		Model:     qaModel,
		MaxTokens: maxTokens,
	})
	if err != nil {
		t.Fatalf("Create QA LLM: %v", err)
	}

	// Create Judge LLM
	judgeLLM, err := llm.NewLLM(llm.ProviderConfig{
		Provider:  judgeProvider,
		Model:     judgeModel,
		MaxTokens: 512,
	})
	if err != nil {
		t.Fatalf("Create Judge LLM: %v", err)
	}

	// Load dataset
	locomoPath := os.Getenv("LOCOMO_PATH")
	if locomoPath == "" {
		candidates := []string{
			"./locomo10.json",
			"../locomo10.json",
		}
		for _, p := range candidates {
			if _, err := os.Stat(p); err == nil {
				locomoPath = p
				break
			}
		}
	}
	if locomoPath == "" {
		t.Skip("LoCoMo dataset not found. Set LOCOMO_PATH.")
	}

	data, err := os.ReadFile(locomoPath)
	if err != nil {
		t.Fatalf("Read LoCoMo: %v", err)
	}

	var dataset locomoDataset
	if err := json.Unmarshal(data, &dataset); err != nil {
		t.Fatalf("Parse LoCoMo: %v", err)
	}
	preflightJudge(t, judgeLLM)

	if maxConvs > 0 && maxConvs < len(dataset) {
		dataset = dataset[:maxConvs]
	}

	// Count QAs by category (excluding adversarial)
	totalQA := 0
	for _, conv := range dataset {
		for _, qa := range conv.QA {
			if qa.Category != 5 {
				totalQA++
			}
		}
	}
	t.Logf("  Conversations: %d, QA pairs (excl. adversarial): %d", len(dataset), totalQA)

	// Concurrency setting
	concurrency := 10
	if v := os.Getenv("LOCOMO_CONCURRENCY"); v != "" {
		concurrency = atoi(v)
	}
	t.Logf("  Concurrency: %d", concurrency)

	// Run benchmark
	totalFacts := 0
	totalStart := time.Now()

	// Collect all work items upfront (recall is fast, do it serially per conversation)
	type workItem struct {
		idx       int // global question index for ordering
		convIdx   int
		query     evalQuery
		category  int
		facts     []types.Fact // recalled facts for this question
		convToday string       // latest date in the conversation
	}

	var work []workItem
	globalIdx := 0

	for convIdx, conv := range dataset {
		facts := loadLocomoFacts(conv.Conversation, convIdx)
		queries := loadLocomoQueries(conv.QA)
		totalFacts += len(facts)

		// Compute "today" from the conversation's latest fact timestamp (not actual today)
		var latestTS time.Time
		for _, f := range facts {
			if f.Timestamp.After(latestTS) {
				latestTS = f.Timestamp
			}
		}
		convToday := latestTS.Format("2006/01/02")

		// Create per-conversation MemoryDB
		tmpDir := t.TempDir()
		config := db.DefaultMemoryConfig()
		config.FullScanThreshold = 10000

		memDB, err := db.NewMemoryDB(tmpDir, llm.NewMockLLM(), config)
		if err != nil {
			t.Fatalf("Create MemoryDB conv %d: %v", convIdx, err)
		}

		if _, err := memDB.InsertBatch(facts); err != nil {
			t.Fatalf("Insert conv %d: %v", convIdx, err)
		}

		storeLen, _ := memDB.Len()
		maxFacts := 50
		if storeLen <= 1000 && storeLen > maxFacts {
			maxFacts = storeLen
		}

		// Do retrieval serially (fast, CPU-bound, needs memDB)
		for qIdx, q := range queries {
			if conv.QA[qIdx].Category == 5 { // skip adversarial
				continue
			}

			var recallResult types.RecallResult
			switch retrieval {
			case retrievalPipeline:
				recallResult, err = pipelineFacts(memDB, q.Query, latestTS, 50, false)
			case retrievalPipelineOwnBudget:
				recallResult, err = pipelineFacts(memDB, q.Query, latestTS, 0, true)
			default:
				recallResult, err = memDB.Recall(q.Query, maxFacts, 0)
			}
			if err != nil {
				t.Logf("  WARN: recall error conv %d q %d: %v", convIdx, qIdx, err)
				work = append(work, workItem{
					idx: globalIdx, convIdx: convIdx, query: q,
					category: conv.QA[qIdx].Category, convToday: convToday,
				})
			} else {
				work = append(work, workItem{
					idx: globalIdx, convIdx: convIdx, query: q,
					category: conv.QA[qIdx].Category, facts: recallResult.Facts,
					convToday: convToday,
				})
			}
			globalIdx++
		}
		memDB.Close()
	}

	t.Logf("  Retrieval complete: %d questions prepared, starting parallel QA+judge...", len(work))

	// Rate limiting: estimate tokens per request and throttle to stay under TPM.
	// Default 1.5M TPM with headroom (Anthropic limit is 2M for most orgs).
	tpmLimit := 1500000
	if v := os.Getenv("LOCOMO_TPM_LIMIT"); v != "" {
		tpmLimit = atoi(v)
	}

	// Estimate avg tokens per request: facts * ~25 tokens/fact + prompt overhead
	avgFactsPerReq := 0
	for _, w := range work {
		avgFactsPerReq += len(w.facts)
	}
	avgFactsPerReq /= max(len(work), 1)
	estTokensPerReq := avgFactsPerReq*25 + 500 // context + prompt + output
	// Each request = QA call + judge call; judge is small (~200 tokens)
	estTokensPerReq += 200

	// Calculate max concurrent requests to stay under TPM
	// Assume each request takes ~2 seconds on average
	avgLatencySec := 2.0
	reqPerMin := 60.0 / avgLatencySec * float64(concurrency)
	tokensPerMin := reqPerMin * float64(estTokensPerReq)

	if tokensPerMin > float64(tpmLimit) {
		// Reduce concurrency to fit
		newConcurrency := int(float64(tpmLimit) / (60.0 / avgLatencySec * float64(estTokensPerReq)))
		if newConcurrency < 1 {
			newConcurrency = 1
		}
		if newConcurrency < concurrency {
			t.Logf("  Rate limiting: ~%d tokens/req, reducing concurrency %d -> %d to stay under %dK TPM",
				estTokensPerReq, concurrency, newConcurrency, tpmLimit/1000)
			concurrency = newConcurrency
		}
	}

	// Parallel QA + judge
	results := make([]locomoQAResult, len(work))
	var overallCorrect int64
	var completed int64

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for i, w := range work {
		wg.Add(1)
		go func(i int, w workItem) {
			defer wg.Done()
			sem <- struct{}{}        // acquire
			defer func() { <-sem }() // release

			if w.facts == nil {
				results[i] = locomoQAResult{
					ConversationIdx: w.convIdx,
					Question:        w.query.Query,
					Category:        w.query.Category,
					GroundTruth:     w.query.FullAnswer,
					GeneratedAnswer: "ERROR: recall failed",
					Correct:         false,
				}
				atomic.AddInt64(&completed, 1)
				return
			}

			// Generate answer
			context := qa.FormatContext(w.facts, 0)
			questionType := qa.ClassifyQuestion(w.query.Query)
			prompt := qa.BuildPrompt(w.query.Query, context, questionType, w.convToday, true)

			qaStart := time.Now()
			rawResponse, err := qaLLM.Generate(prompt)
			qaLatency := float64(time.Since(qaStart).Microseconds()) / 1000.0

			var generated string
			if err != nil {
				fmt.Fprintf(os.Stderr, "  [conv %d, q %d] QA error: %v\n", w.convIdx, i, err)
				generated = "NOT FOUND"
			} else {
				generated = qa.StripCitations(rawResponse)
			}

			// Judge
			correct, explanation, judgeLatency := llmJudgeAnswer(
				w.query.Query, generated, w.query.FullAnswer, judgeLLM, "",
			)

			if correct {
				atomic.AddInt64(&overallCorrect, 1)
			}

			results[i] = locomoQAResult{
				ConversationIdx: w.convIdx,
				Question:        w.query.Query,
				Category:        w.query.Category,
				GroundTruth:     w.query.FullAnswer,
				GeneratedAnswer: generated,
				Correct:         correct,
				Explanation:     explanation,
				QALatencyMs:     qaLatency,
				JudgeLatencyMs:  judgeLatency,
				NumFacts:        len(w.facts),
				ContextChars:    len(context),
			}

			done := atomic.AddInt64(&completed, 1)
			if done%20 == 0 {
				correct := atomic.LoadInt64(&overallCorrect)
				fmt.Fprintf(os.Stderr, "  [%d/%d] accuracy=%.1f%%, elapsed=%.0fs\n",
					done, len(work), float64(correct)/float64(done)*100,
					time.Since(totalStart).Seconds())
			}
		}(i, w)
	}

	wg.Wait()

	// Convert to slice and compute per-conversation stats
	allResults := results
	for convIdx := range dataset {
		convCorrect := 0
		convTotal := 0
		convFacts := 0
		for _, r := range allResults {
			if r.ConversationIdx == convIdx {
				convTotal++
				if r.Correct {
					convCorrect++
				}
				if r.NumFacts > convFacts {
					convFacts = r.NumFacts
				}
			}
		}
		if convTotal > 0 {
			t.Logf("  Conversation %d: %d/%d correct (%.1f%%)",
				convIdx, convCorrect, convTotal,
				float64(convCorrect)/float64(convTotal)*100)
		}
	}

	totalTime := time.Since(totalStart)

	// Aggregate by category
	byCategory := make(map[string]*categoryResult)
	for _, r := range allResults {
		cat, ok := byCategory[r.Category]
		if !ok {
			cat = &categoryResult{}
			byCategory[r.Category] = cat
		}
		cat.Count++
		if r.Correct {
			cat.Correct++
		}
	}

	// Print results
	t.Logf("\n=== LoCoMo QA RESULTS ===")
	t.Logf("Provider: %s, Model: %s", qaProvider, qaModel)
	t.Logf("Total facts: %d, Total questions: %d", totalFacts, len(allResults))
	t.Logf("Overall accuracy: %.1f%% (%d/%d)",
		float64(overallCorrect)/float64(len(allResults))*100, int(overallCorrect), len(allResults))
	judgeFallbacks := 0
	for _, r := range allResults {
		if isJudgeFallback(r.Explanation) {
			judgeFallbacks++
		}
	}
	failOnJudgeFallbacks(t, "LoCoMo "+qaModel, judgeFallbacks)

	categories := make([]string, 0, len(byCategory))
	for cat := range byCategory {
		categories = append(categories, cat)
	}
	sort.Strings(categories)

	t.Logf("\n--- Per-category ---")
	for _, cat := range categories {
		cr := byCategory[cat]
		cr.Accuracy = float64(cr.Correct) / float64(cr.Count)
		t.Logf("  %-15s: %.1f%% (%d/%d)", cat, cr.Accuracy*100, cr.Correct, cr.Count)
	}

	t.Logf("\n--- Competitor comparison ---")
	t.Logf("  shmem (this run):  %.1f%%", float64(int(overallCorrect))/float64(len(allResults))*100)
	t.Logf("  Letta:             74.0%%")
	t.Logf("  mem0 (best):       68.5%%")
	t.Logf("  Zep:               63.8%%")

	t.Logf("\nTotal time: %.1fs (avg %.1fs per question)",
		totalTime.Seconds(), totalTime.Seconds()/float64(len(allResults)))

	// Save results
	byCatMap := make(map[string]categoryResult, len(byCategory))
	for cat, cr := range byCategory {
		byCatMap[cat] = *cr
	}

	output := locomoQAOutput{
		Benchmark:       "LoCoMo",
		Provider:        qaProvider,
		QAModel:         qaModel,
		JudgeModel:      judgeModel,
		Retrieval:       retrieval,
		MaxTokens:       maxTokens,
		Timestamp:       time.Now().Format(time.RFC3339),
		TotalFacts:      totalFacts,
		TotalQuestions:  len(allResults),
		OverallAccuracy: float64(int(overallCorrect)) / float64(len(allResults)),
		ByCategory:      byCatMap,
		PerQuestion:     allResults,
		TotalTimeS:      totalTime.Seconds(),
		Competitors: map[string]float64{
			"letta":     0.740,
			"mem0_best": 0.685,
			"mem0_low":  0.669,
			"zep":       0.638,
		},
	}

	// Create output directory if needed
	outputDir := filepath.Dir(outputPath)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		t.Logf("WARN: cannot create output dir: %v", err)
	}

	jsonData, _ := json.MarshalIndent(output, "", "  ")
	if err := os.WriteFile(outputPath, jsonData, 0644); err != nil {
		t.Logf("WARN: failed to save results: %v", err)
	} else {
		t.Logf("Results saved to %s", outputPath)
	}
}

func TestPerformanceMicro(t *testing.T) {
	// Quick performance microbenchmark — no dataset needed
	tmp := t.TempDir()
	config := db.DefaultMemoryConfig()
	memDB, err := db.NewMemoryDB(tmp, llm.NewMockLLM(), config)
	if err != nil {
		t.Fatalf("Create MemoryDB: %v", err)
	}
	defer memDB.Close()

	// Insert 1000 facts
	t.Logf("Inserting 1000 facts...")
	start := time.Now()
	for i := 0; i < 1000; i++ {
		content := fmt.Sprintf("This is test fact number %d about topic %d with content variation %d",
			i, i%10, i%3)
		_, err := memDB.Insert(content, types.SourceUser, time.Now().Add(time.Duration(i)*time.Minute), nil)
		if err != nil {
			t.Fatalf("Insert %d: %v", i, err)
		}
	}
	insertDuration := time.Since(start)
	t.Logf("Insert 1000 facts: %.1fms (%.0f facts/sec)",
		float64(insertDuration.Microseconds())/1000.0,
		1000.0/(insertDuration.Seconds()))

	// Run 100 recalls
	queries := []string{
		"What topic was discussed?",
		"Tell me about test facts",
		"When was the content created?",
		"What variations exist?",
		"How many facts about topic 5?",
	}
	t.Logf("Running 100 recalls...")
	start = time.Now()
	for i := 0; i < 100; i++ {
		q := queries[i%len(queries)]
		_, err := memDB.Recall(q, 50, 0)
		if err != nil {
			t.Fatalf("Recall: %v", err)
		}
	}
	recallDuration := time.Since(start)
	t.Logf("100 recalls: %.1fms total, %.1fms avg",
		float64(recallDuration.Microseconds())/1000.0,
		float64(recallDuration.Microseconds())/1000.0/100.0)

	// Save and reload
	t.Logf("Save + reload...")
	if err := memDB.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	memDB.Close()

	start = time.Now()
	memDB2, err := db.Open(tmp, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer memDB2.Close()
	reloadDuration := time.Since(start)
	t.Logf("Reload 1000 facts: %.1fms", float64(reloadDuration.Microseconds())/1000.0)

	n, _ := memDB2.Len()
	t.Logf("Verified: %d facts loaded", n)
}
