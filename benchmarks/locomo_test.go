// Package benchmarks provides evaluation benchmarks for shmem-go.
//
// Run with: go test -v -timeout 300s ./benchmarks/ -run TestLOCOMO
package benchmarks

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// loadLocomoFacts turns one conversation into facts, one per turn, each
// tagged with project (field and metadata) unless project is "".
func loadLocomoFacts(conv map[string]interface{}, convIdx int, project string) []types.Fact {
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
				ID:        types.NewFactID(),
				Content:   fmt.Sprintf("%s%s: %s", datePrefix, speaker, text),
				Source:    source,
				Timestamp: ts,
				Project:   project,
				Metadata: map[string]string{
					"conversation_idx": fmt.Sprintf("%d", convIdx),
					"session_idx":      fmt.Sprintf("%d", i),
					"turn_idx":         fmt.Sprintf("%d", turnIdx),
					"dia_id":           diaID,
					"speaker":          speaker,
				},
			}
			if project != "" {
				fact.Metadata["project"] = project
			}
			facts = append(facts, fact)
		}
	}
	return facts
}

func loadLocomoQueries(qas []locomoQA) []evalQuery {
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
		facts := loadLocomoFacts(conv.Conversation, i, locomoProject())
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

// LOCOMO_ARM values. The retrieval arm is the harness as it has always run;
// the other two are the BEAM harness's arms, reused so the three benchmarks
// in the unified harness answer "with shmem versus without" the same way.
const (
	locomoArmRetrieval = "retrieval" // memDB.Recall + the benchmark's concise prompt
	locomoArmAsk       = "ask"       // qa.Pipeline.Ask: the production path
	locomoArmNone      = "none"      // no store: the shmem prompt with empty context
	locomoArmFull      = "full"      // no store: the whole conversation in the prompt (fullcontext_test.go)
)

// locomoProject is the project tag on every LoCoMo fact (field and
// metadata), so the provenance preamble reads the same on every arm and the
// tag is an exact selector. LOCOMO_PROJECT overrides it.
func locomoProject() string {
	return beamEnv("LOCOMO_PROJECT", "locomo")
}

// locomoStoreFacts is a conversation's facts as every LoCoMo QA arm stores
// them: loadLocomoFacts plus the retrieval replay's session ids (for session
// neighbours) and its stable turn-keyed fact ids.
func locomoStoreFacts(conv map[string]interface{}, convIdx int, project string) []types.Fact {
	facts := loadLocomoFacts(conv, convIdx, project)
	setLocomoSessionIDs(facts, convIdx)
	assignTurnIDs("locomo", fmt.Sprintf("c%d", convIdx), facts, locomoTurnKey)
	return facts
}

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
	NumFacts        int     `json:"num_facts"` // facts in the prompt; same as facts_consulted

	// The per-question record the unified harness emits (see
	// beamQuestionResult). conversation_id is the conversation's index in
	// the dataset, the same number conversation_idx carries.
	Benchmark      string  `json:"benchmark"`
	Arm            string  `json:"arm"`
	ConversationID int     `json:"conversation_id"`
	HaystackFacts  int     `json:"haystack_facts"`
	FactsConsulted int     `json:"facts_consulted"`
	Budget         int     `json:"budget"`
	PromptChars    int     `json:"prompt_chars"`
	ClassifiedType string  `json:"classified_type,omitempty"`
	Classifier     string  `json:"classifier,omitempty"`
	TimeFiltered   bool    `json:"time_filtered"`
	RetrievalMs    float64 `json:"retrieval_ms"`
	QANote         string  `json:"qa_note,omitempty"`
	// full arm only.
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	HistoryTokens    int `json:"history_tokens,omitempty"`
	// The retrieval replay's id ("c<conversation>-q<index into its qa
	// list>"), and on the ask arm the retrieval arm, the facts in the
	// prompt, and the facts the context budget left out.
	ReplayID     string   `json:"replay_id"`
	RetrievalArm string   `json:"retrieval_arm,omitempty"`
	FactIDs      []string `json:"fact_ids,omitempty"`
	FactsDropped int      `json:"facts_dropped,omitempty"`
}

// locomoQAOutput is the JSON output format for benchmark results.
type locomoQAOutput struct {
	Benchmark       string                    `json:"benchmark"`
	Arm             string                    `json:"arm"`
	RetrievalArm    string                    `json:"retrieval_arm,omitempty"`
	Project         string                    `json:"project"`
	ShmemVersion    string                    `json:"shmem_version"`
	Provider        string                    `json:"provider"`
	QAModel         string                    `json:"qa_model"`
	JudgeProvider   string                    `json:"judge_provider"`
	JudgeModel      string                    `json:"judge_model"`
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

// locomoRetrieval is the retrieval arm's QA step: the facts a flat Recall
// over the conversation's store returned, formatted into the benchmark's
// concise prompt. The recall itself ran earlier, serially, and its latency
// and budget are passed in so the record carries them.
func locomoRetrieval(qaLLM llm.LLM, question string, facts []types.Fact, budget int, retrievalMs float64, today string) (beamArmOutcome, error) {
	out := beamArmOutcome{FactsConsulted: len(facts), Budget: budget, RetrievalMs: retrievalMs, Classifier: "regex"}
	context := qa.FormatContext(facts, 0)
	qt := qa.ClassifyQuestion(question)
	prompt := qa.BuildPrompt(question, context, qt, today, true)
	out.PromptChars = len(prompt)
	out.ClassifiedType = string(qt)
	start := time.Now()
	raw, err := qaLLM.Generate(prompt)
	out.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	out.Raw = raw
	if err != nil {
		return out, err
	}
	out.Answer = qa.StripCitations(qa.ExtractAnswer(raw, qt))
	return out, nil
}

// TestLoCoMoBenchmark runs the full LoCoMo QA benchmark with LLM judge.
//
// Arms (LOCOMO_ARM): retrieval (default; memDB.Recall and a hand-built
// prompt, the harness as it has always run), ask (qa.Pipeline.Ask over the
// conversation's store, the production path, with the conversation's last
// timestamp as "now"), none (no store; the same shmem prompt with an empty
// context, the "without shmem" baseline). Every fact is tagged with the
// project LOCOMO_PROJECT (default locomo).
//
// Usage:
//
//	set -a && source .env && set +a
//	SHMEM_QA_PROVIDER=openrouter SHMEM_QA_MODEL=google/gemini-3.8-flash \
//	  go test -v -run TestLoCoMoBenchmark -timeout 0 ./benchmarks/
//
// Ask-arm invocation (Haiku answers, Sonnet judges, production path):
//
//	SHMEM_QA_PROVIDER=anthropic SHMEM_QA_MODEL=claude-haiku-5-5 \
//	  SHMEM_TEST_JUDGE_MODEL=claude-sonnet-5 LOCOMO_ARM=ask \
//	  LOCOMO_PATH=... LOCOMO_OUTPUT=... \
//	  go test -tags sqlite_fts5 -run TestLoCoMoBenchmark -v -timeout 0 ./benchmarks/
//
// Other knobs: SHMEM_TEST_JUDGE_PROVIDER (default: the QA provider),
// LOCOMO_MAX_CONVERSATIONS, LOCOMO_CONCURRENCY, LOCOMO_TPM_LIMIT,
// LOCOMO_OUTPUT (a file path).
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

	arm := beamEnv("LOCOMO_ARM", locomoArmRetrieval)
	switch arm {
	case locomoArmRetrieval, locomoArmAsk, locomoArmNone, locomoArmFull:
	default:
		t.Fatalf("LOCOMO_ARM must be %s, %s, %s or %s, got %q", locomoArmRetrieval, locomoArmAsk, locomoArmNone, locomoArmFull, arm)
	}
	project := locomoProject()
	retrievalArmName := ""
	if arm == locomoArmAsk {
		retrievalArmName = requireRetrievalArm(t)
	} else if os.Getenv(retrievalArmEnv) != "" {
		t.Fatalf("%s applies to the ask arm only (LOCOMO_ARM=ask)", retrievalArmEnv)
	}
	ids := loadQuestionIDs(t)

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

	shmemVersion := shmemVersionString()
	t.Logf("LoCoMo QA Benchmark")
	t.Logf("  Arm: %s, project: %s, shmem: %s", arm, project, shmemVersion)
	t.Logf("  QA provider: %s, model: %s", qaProvider, qaModel)
	t.Logf("  Judge provider: %s, model: %s", judgeProvider, judgeModel)
	t.Logf("  Max conversations: %d", maxConvs)
	t.Logf("  Output: %s", outputPath)

	// Before the clients: they take their HTTP transport when built.
	finishUsage := installUsageMeter(t, "locomo-"+arm)

	// Create QA LLM
	qaLLM, err := benchNewLLM(llm.ProviderConfig{
		Provider:  qaProvider,
		Model:     qaModel,
		MaxTokens: 2048,
	}, "reader")
	if err != nil {
		t.Fatalf("Create QA LLM: %v", err)
	}
	var full *fullContextLLM
	if arm == locomoArmFull {
		full, err = newFullContextLLM(qaProvider, qaModel, 2048)
		if err != nil {
			t.Fatalf("full arm: %v", err)
		}
	}
	// full arm: one history block per conversation, its token count, and
	// the gate that writes it to the cache once.
	convHistory := map[int]string{}
	convHistoryTokens := map[int]int{}
	gate := newFullContextGate()

	// Create Judge LLM
	judgeLLM, err := benchNewLLM(llm.ProviderConfig{
		Provider:  judgeProvider,
		Model:     judgeModel,
		MaxTokens: 512,
	}, "judge")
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

	// Count QAs by category (excluding adversarial). selectedQA is
	// SHMEM_TEST_QUESTION_IDS by the replay's id "c<conversation>-q<index>".
	totalQA := 0
	selectedQA := func(convIdx, qIdx int) bool { return ids.want(fmt.Sprintf("c%d-q%d", convIdx, qIdx)) }
	for ci, conv := range dataset {
		for qi, qa := range conv.QA {
			if qa.Category != 5 && selectedQA(ci, qi) {
				totalQA++
			}
		}
	}
	ids.requireSomeSelected(t)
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

	// Collect all work items upfront. On the retrieval arm the recall runs
	// here, serially per conversation, and the store is closed once its
	// questions are prepared. On the ask arm Ask does its own recall at QA
	// time, so the conversation's store stays open (one per conversation,
	// shared by that conversation's parallel questions) until every answer
	// is in. The none arm builds no store.
	type workItem struct {
		idx          int // global question index for ordering
		convIdx      int
		qIdx         int // index into the conversation's qa list
		query        evalQuery
		category     int
		facts        []types.Fact // retrieval arm: recalled facts for this question
		recallFailed bool         // retrieval arm: Recall returned an error
		retrievalMs  float64      // retrieval arm: Recall latency
		budget       int          // retrieval arm: the maxFacts Recall was given
		haystack     int          // facts in the conversation's store
		convToday    string       // latest date in the conversation
		now          time.Time    // the same instant, for Ask
		memDB        *db.MemoryDB // ask arm: the conversation's open store
	}

	var work []workItem
	var openStores []*db.MemoryDB
	defer func() {
		for _, s := range openStores {
			s.Close()
		}
	}()
	globalIdx := 0

	for convIdx, conv := range dataset {
		facts := locomoStoreFacts(conv.Conversation, convIdx, project)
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
		var memDB *db.MemoryDB
		maxFacts := 50
		if arm == locomoArmFull {
			convHistory[convIdx] = fullContextHistory(facts)
			if len(queries) > 0 {
				n, fits, err := fullContextFits(full, convHistory[convIdx], queries[0].Query, latestTS)
				if err != nil {
					t.Fatalf("count history tokens conv %d: %v", convIdx, err)
				}
				if !fits {
					// LoCoMo conversations are far inside the window; a
					// miscount here is a bug, not a result.
					t.Fatalf("conv %d history is %d tokens, over the %d window", convIdx, n, fullContextWindow)
				}
				convHistoryTokens[convIdx] = n
				t.Logf("  conv %d: %d facts, history %d tokens", convIdx, len(facts), n)
			}
		}
		var want []int
		for qIdx := range queries {
			if conv.QA[qIdx].Category != 5 && selectedQA(convIdx, qIdx) {
				want = append(want, qIdx)
			}
		}
		if len(want) == 0 {
			continue
		}
		if arm == locomoArmRetrieval || arm == locomoArmAsk {
			tmpDir := t.TempDir()
			// benchMemoryConfig: FullScanThreshold 10000, as before, plus
			// the shared SHMEM_BENCH_* toggles, as the replay builds it.
			memDB, err = db.NewMemoryDB(tmpDir, llm.NewMockLLM(), benchMemoryConfig())
			if err != nil {
				t.Fatalf("Create MemoryDB conv %d: %v", convIdx, err)
			}

			if _, err := memDB.InsertBatch(facts); err != nil {
				t.Fatalf("Insert conv %d: %v", convIdx, err)
			}

			storeLen, _ := memDB.Len()
			if storeLen <= 1000 && storeLen > maxFacts {
				maxFacts = storeLen
			}
		}

		for _, qIdx := range want { // adversarial and unselected questions are out
			q := queries[qIdx]
			w := workItem{
				qIdx: qIdx,
				idx:  globalIdx, convIdx: convIdx, query: q,
				category: conv.QA[qIdx].Category, convToday: convToday, now: latestTS,
				haystack: len(facts), budget: maxFacts,
			}
			switch arm {
			case locomoArmRetrieval:
				// Do retrieval serially (fast, CPU-bound, needs memDB)
				t0 := time.Now()
				recallResult, err := memDB.Recall(q.Query, maxFacts, 0)
				w.retrievalMs = float64(time.Since(t0).Microseconds()) / 1000.0
				if err != nil {
					t.Logf("  WARN: recall error conv %d q %d: %v", convIdx, qIdx, err)
					w.recallFailed = true
				} else {
					w.facts = recallResult.Facts
				}
			case locomoArmAsk:
				w.memDB = memDB
			}
			work = append(work, w)
			globalIdx++
		}
		switch arm {
		case locomoArmAsk:
			openStores = append(openStores, memDB)
		case locomoArmRetrieval:
			memDB.Close()
		}
	}

	t.Logf("  Retrieval complete: %d questions prepared, starting parallel QA+judge...", len(work))

	// Rate limiting: estimate tokens per request and throttle to stay under TPM.
	// Default 1.5M TPM with headroom (Anthropic limit is 2M for most orgs).
	tpmLimit := 1500000
	if v := os.Getenv("LOCOMO_TPM_LIMIT"); v != "" {
		tpmLimit = atoi(v)
	}

	// Estimate avg tokens per request: facts * ~25 tokens/fact + prompt overhead.
	// The ask arm recalls at QA time, so its count is the budget Recall would
	// get, an upper bound; the none arm sends no facts.
	avgFactsPerReq := 0
	for _, w := range work {
		switch arm {
		case locomoArmRetrieval:
			avgFactsPerReq += len(w.facts)
		case locomoArmAsk:
			avgFactsPerReq += w.budget
		case locomoArmFull:
			avgFactsPerReq += w.haystack
		}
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

			base := locomoQAResult{
				ConversationIdx: w.convIdx,
				Question:        w.query.Query,
				Category:        w.query.Category,
				GroundTruth:     w.query.FullAnswer,
				Benchmark:       "locomo",
				Arm:             arm,
				ReplayID:        fmt.Sprintf("c%d-q%d", w.convIdx, w.qIdx),
				RetrievalArm:    retrievalArmName,
				ConversationID:  w.convIdx,
				HaystackFacts:   w.haystack,
			}

			if w.recallFailed {
				base.GeneratedAnswer = "ERROR: recall failed"
				base.RetrievalMs = w.retrievalMs
				base.Budget = w.budget
				results[i] = base
				atomic.AddInt64(&completed, 1)
				return
			}

			// Generate answer on the selected arm. Ask and the no-context
			// arm turn an exhausted output budget into an empty answer with
			// a note; any other QA error is logged and answered "NOT FOUND",
			// as the retrieval arm has always done, so one bad call does not
			// end the run.
			var out beamArmOutcome
			var err error
			switch arm {
			case locomoArmAsk:
				out, err = beamAsk(w.memDB, qaLLM, w.query.Query, w.now)
			case locomoArmNone:
				out, err = beamNoContext(qaLLM, w.query.Query, w.now)
			case locomoArmFull:
				gate.run(w.convIdx, func() {
					out, err = beamFullContext(full, convHistory[w.convIdx], w.haystack, w.query.Query, w.now)
				})
			default:
				out, err = locomoRetrieval(qaLLM, w.query.Query, w.facts, w.budget, w.retrievalMs, w.convToday)
			}
			generated := out.Answer
			if err != nil {
				fmt.Fprintf(os.Stderr, "  [conv %d, q %d] QA error: %v\n", w.convIdx, i, err)
				generated = "NOT FOUND"
				out.Note = "QA error: " + err.Error()
			}

			// Judge
			correct, explanation, judgeLatency := llmJudgeAnswer(
				w.query.Query, generated, w.query.FullAnswer, judgeLLM, "",
			)

			if correct {
				atomic.AddInt64(&overallCorrect, 1)
			}

			base.GeneratedAnswer = generated
			base.Correct = correct
			base.Explanation = explanation
			base.QALatencyMs = out.LatencyMs
			base.JudgeLatencyMs = judgeLatency
			base.NumFacts = out.FactsConsulted
			base.FactsConsulted = out.FactsConsulted
			base.Budget = out.Budget
			base.PromptChars = out.PromptChars
			base.ClassifiedType = out.ClassifiedType
			base.Classifier = out.Classifier
			base.TimeFiltered = out.TimeFiltered
			base.RetrievalMs = out.RetrievalMs
			base.QANote = out.Note
			base.FactIDs = out.FactIDs
			base.FactsDropped = out.FactsDropped
			base.PromptTokens = out.PromptTokens
			base.CacheReadTokens = out.CacheReadTokens
			base.CacheWriteTokens = out.CacheWriteTokens
			base.HistoryTokens = convHistoryTokens[w.convIdx]
			results[i] = base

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
	t.Logf("Arm: %s", arm)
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
		Arm:             arm,
		RetrievalArm:    retrievalArmName,
		Project:         project,
		ShmemVersion:    shmemVersion,
		Provider:        qaProvider,
		QAModel:         qaModel,
		JudgeProvider:   judgeProvider,
		JudgeModel:      judgeModel,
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
	outputDir := "results/benchmarks"
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		t.Logf("WARN: cannot create output dir: %v", err)
	}

	jsonData, _ := json.MarshalIndent(output, "", "  ")
	if err := os.WriteFile(outputPath, jsonData, 0644); err != nil {
		t.Logf("WARN: failed to save results: %v", err)
	} else {
		t.Logf("Results saved to %s", outputPath)
	}
	finishUsage(len(results))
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

// --- Offline checks (no API key, run in CI) ---

// locomoTinyConversation is one two-session conversation in the shape the
// dataset's "conversation" object has after json.Unmarshal into
// map[string]interface{}.
func locomoTinyConversation() map[string]interface{} {
	turn := func(speaker, diaID, text string) interface{} {
		return map[string]interface{}{"speaker": speaker, "dia_id": diaID, "text": text}
	}
	return map[string]interface{}{
		"session_1_date_time": "1:56 pm on 8 May, 2023",
		"session_1": []interface{}{
			turn("Caroline", "D1:1", "I adopted a golden retriever puppy named Biscuit last week."),
			turn("Melanie", "D1:2", "That is wonderful! I have been painting landscapes on weekends."),
		},
		"session_2_date_time": "7:10 am on 25 May, 2023",
		"session_2": []interface{}{
			turn("Caroline", "D2:1", "Biscuit chewed through my running shoes, so I bought new ones."),
			turn("Melanie", "D2:2", "Ha! My landscape of the harbour sold at the market on Sunday."),
		},
	}
}

func TestLoCoMoFactsTaggedWithProject(t *testing.T) {
	facts := loadLocomoFacts(locomoTinyConversation(), 3, "locomo")
	if len(facts) != 4 {
		t.Fatalf("got %d facts, want 4", len(facts))
	}
	for i, f := range facts {
		if f.Project != "locomo" {
			t.Errorf("fact %d Project = %q, want locomo", i, f.Project)
		}
		if f.Metadata["project"] != "locomo" {
			t.Errorf("fact %d Metadata[project] = %q, want locomo", i, f.Metadata["project"])
		}
		if f.Metadata["conversation_idx"] != "3" {
			t.Errorf("fact %d conversation_idx = %q, want 3", i, f.Metadata["conversation_idx"])
		}
		if f.Metadata["dia_id"] == "" || f.Metadata["speaker"] == "" || f.Metadata["session_idx"] == "" {
			t.Errorf("fact %d lost its dataset metadata: %v", i, f.Metadata)
		}
	}
	if got := facts[0].Timestamp.UTC().Format(time.RFC3339); got != "2023-05-08T13:56:00Z" {
		t.Errorf("fact 0 timestamp %s, want 2023-05-08T13:56:00Z", got)
	}
	if !strings.HasPrefix(facts[0].Content, "[08 May 2023] Caroline: ") {
		t.Errorf("content should carry the date prefix and speaker: %q", facts[0].Content)
	}

	// The tag follows the project argument, which the harness takes from
	// LOCOMO_PROJECT.
	t.Setenv("LOCOMO_PROJECT", "")
	if got := locomoProject(); got != "locomo" {
		t.Errorf("locomoProject() = %q, want locomo", got)
	}
	t.Setenv("LOCOMO_PROJECT", "locomo-smoke")
	if got := locomoProject(); got != "locomo-smoke" {
		t.Errorf("locomoProject() = %q, want locomo-smoke", got)
	}
	tagged := loadLocomoFacts(locomoTinyConversation(), 0, locomoProject())
	if tagged[0].Project != "locomo-smoke" || tagged[0].Metadata["project"] != "locomo-smoke" {
		t.Errorf("override not applied: Project=%q metadata=%q", tagged[0].Project, tagged[0].Metadata["project"])
	}
}

// TestLoCoMoNoneArmPromptOffline runs the none arm against a generating mock:
// the prompt carries the question and the conversation's "today" but no
// facts, and the reply is extracted as the answer.
func TestLoCoMoNoneArmPromptOffline(t *testing.T) {
	reader := &fixedReader{MockLLM: llm.NewMockLLM(), reply: "Biscuit"}
	now := time.Date(2023, 5, 25, 7, 13, 0, 0, time.UTC)
	out, err := beamNoContext(reader, "What is the name of Caroline's puppy?", now)
	if err != nil {
		t.Fatalf("none arm: %v", err)
	}
	if !strings.Contains(reader.prompt, "What is the name of Caroline's puppy?") {
		t.Errorf("prompt lacks the question:\n%s", reader.prompt)
	}
	if !strings.Contains(reader.prompt, "2023/05/25") {
		t.Errorf("prompt lacks the conversation's today:\n%s", reader.prompt)
	}
	if strings.Contains(reader.prompt, "Biscuit") {
		t.Errorf("none arm must send no facts, but the prompt mentions the puppy:\n%s", reader.prompt)
	}
	if out.FactsConsulted != 0 || out.Budget != 0 || out.TimeFiltered {
		t.Errorf("none arm consulted facts: %+v", out)
	}
	if out.Answer == "" || out.PromptChars != len(reader.prompt) || out.Classifier != "regex" {
		t.Errorf("unexpected outcome: %+v", out)
	}
}

// TestLoCoMoAskArmOffline runs the ask arm against a real store built from
// the tiny conversation and a generating mock, the way the harness does on
// LOCOMO_ARM=ask: the store stays open while Ask recalls from it, and the
// record carries what Ask consulted.
func TestLoCoMoAskArmOffline(t *testing.T) {
	t.Setenv("SHMEM_QA_MAX_FACTS", "")
	t.Setenv("SHMEM_QA_CLASSIFIER", "")
	facts := loadLocomoFacts(locomoTinyConversation(), 0, "locomo")
	memDB, err := db.NewMemoryDB(t.TempDir(), llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	defer memDB.Close()
	if _, err := memDB.InsertBatch(facts); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var latest time.Time
	for _, f := range facts {
		if f.Timestamp.After(latest) {
			latest = f.Timestamp
		}
	}

	reader := &fixedReader{MockLLM: llm.NewMockLLM(), reply: "Biscuit"}
	out, err := beamAsk(memDB, reader, "What is the name of Caroline's puppy?", latest)
	if err != nil {
		t.Fatalf("ask arm: %v", err)
	}
	if out.FactsConsulted == 0 || out.Budget == 0 {
		t.Errorf("ask arm consulted no facts: %+v", out)
	}
	if !strings.Contains(reader.prompt, "golden retriever puppy named Biscuit") {
		t.Errorf("prompt lacks the recalled fact:\n%s", reader.prompt)
	}
	if !strings.Contains(reader.prompt, "2023/05/25") {
		t.Errorf("prompt lacks the conversation's today:\n%s", reader.prompt)
	}
	if out.Answer != "Biscuit" || out.ClassifiedType == "" || out.PromptChars == 0 {
		t.Errorf("unexpected outcome: %+v", out)
	}
}

// TestLoCoMoRetrievalArmOffline runs the default arm's QA step with a
// generating mock: the recalled facts go into the concise prompt, and the
// record carries the recall's budget and latency.
func TestLoCoMoRetrievalArmOffline(t *testing.T) {
	facts := loadLocomoFacts(locomoTinyConversation(), 0, "locomo")
	reader := &fixedReader{MockLLM: llm.NewMockLLM(), reply: "Biscuit"}
	out, err := locomoRetrieval(reader, "What is the name of Caroline's puppy?", facts[:2], 50, 1.5, "2023/05/25")
	if err != nil {
		t.Fatalf("retrieval arm: %v", err)
	}
	if out.FactsConsulted != 2 || out.Budget != 50 || out.RetrievalMs != 1.5 || out.Classifier != "regex" {
		t.Errorf("unexpected outcome: %+v", out)
	}
	if !strings.Contains(reader.prompt, "golden retriever puppy named Biscuit") || !strings.Contains(reader.prompt, "2023/05/25") {
		t.Errorf("prompt lacks the facts or today:\n%s", reader.prompt)
	}
	if out.Answer != "Biscuit" || out.PromptChars != len(reader.prompt) {
		t.Errorf("unexpected outcome: %+v", out)
	}
}
