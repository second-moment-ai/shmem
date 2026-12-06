// Package benchmarks — Multi-model LongMemEval study.
//
// Runs the LongMemEval QA benchmark across multiple LLM providers/models,
// producing per-model JSON results for accuracy vs latency comparison.
//
// Usage:
//
//	go test -v -timeout 0 ./benchmarks/ -run TestLongMemEvalStudy
//
// Configuration via benchmarks/study_config.json (see StudyConfig).
// Each model's results are saved to results/study/<model_name>.json with
// resume support — already-answered questions are skipped on restart.
package benchmarks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// judgeModel is the single source of truth for which model judges QA answers,
// used by both the sync and batch paths. Previously hardcoded separately in
// three places (sync judge LLM, batch judge request's Model, batch judge
// request's Temperature check) — that duplication is exactly what caused the
// judge-temperature bug (2026-07-21): the Temperature check was accidentally
// wired to the QA model instead of this one. One constant, one place to
// change it.
//
// claude-sonnet-5 chosen over claude-haiku-4-5 (2026-07-21): more capable,
// and already on Anthropic's temperature deny-list (rejects explicit
// temperature outright), so we never attempt to set it — sidesteps the whole
// class of "did we send the right temperature to the judge" bugs rather than
// just fixing this instance of it. Verified empirically stable: two
// independent judge passes over the same 500 answers agreed 499/500 (99.8%),
// vs. GPT-4o (the LongMemEval paper's own judge) at 98.0% self-agreement on
// the same test.
const judgeModel = "claude-sonnet-5"

// --- Study configuration ---

type StudyConfig struct {
	MaxFacts     int          `json:"max_facts"`
	MaxQuestions int          `json:"max_questions"` // 0 = all questions
	Stratified   bool         `json:"stratified"`    // sample MaxQuestions proportionally across question types
	Concurrency  int          `json:"concurrency"`   // default parallel QA+judge workers (0 = 1)
	OutputDir    string       `json:"output_dir"`
	Models       []ModelEntry `json:"models"`

	// filter is set from LONGMEMEVAL_ID_FILE, not from the config file.
	// Unexported so json.Unmarshal leaves it alone; cfg already reaches all
	// three execution paths, so this needs no signature changes.
	filter *questionFilter
}

type ModelEntry struct {
	Name        string                 `json:"name"`        // human-readable name (used in output filename)
	Provider    string                 `json:"provider"`    // "anthropic", "openai", "gemini", "ollama"
	Model       string                 `json:"model"`       // model ID for the provider
	BaseURL     string                 `json:"base_url"`    // for openai-compatible providers
	APIKey      string                 `json:"api_key"`     // env var name (e.g., "OPENAI_API_KEY")
	MaxRPM      int                    `json:"max_rpm"`     // optional: max requests per minute (0 = unlimited)
	Concurrency int                    `json:"concurrency"` // per-model override (0 = use StudyConfig default)
	Batch       bool                   `json:"batch"`       // use Anthropic Batch API (50% cheaper, Anthropic only)
	ExtraBody   map[string]interface{} `json:"extra_body"`  // extra fields in LLM request (e.g., OpenRouter provider routing)
	// MaxTokens overrides the QA call's max_tokens budget (0 = use the
	// harness default). Reasoning-capable models called through an
	// OpenAI-compatible endpoint (Together/OpenRouter) bill and count
	// reasoning tokens against this SAME budget — unlike Anthropic's
	// extended thinking, which has a separate allocation — so a model with
	// long reasoning traces can exhaust the budget before emitting any
	// final-answer text, silently producing an empty generated_answer.
	// Confirmed live 2026-07-21: qwen3.5-397b-a17b returned empty answers on
	// 22.6% of questions at the 2048 default; every other sync/reasoning
	// model in the same study showed a smaller but nonzero rate (3-10%).
	MaxTokens int `json:"max_tokens"`
}

// --- Per-model output ---

type StudyModelResult struct {
	ModelName string `json:"model_name"`
	Provider  string `json:"provider"`
	ModelID   string `json:"model_id"`
	// Corpus is what the accuracy below was measured against. Without it an
	// accuracy is uninterpretable: the oracle and _s corpora differ by ~75x
	// in haystack size and tens of points in score.
	Corpus          corpusInfo                 `json:"corpus"`
	OverallAccuracy float64                    `json:"overall_accuracy"`
	AvgQALatencyMs  float64                    `json:"avg_qa_latency_ms"`
	TotalTimeS      float64                    `json:"total_time_s"`
	ByType          map[string]StudyTypeResult `json:"by_type"`
	// Arm is "retrieval", "no_context", "full_context" or "ask". Without it a
	// no-context floor and a retrieval arm are two files holding an accuracy
	// and nothing that distinguishes them -- the arm lived only in whatever
	// directory name the operator chose.
	Arm string `json:"arm"`
	// BudgetMode is the raw SHMEM_BENCH_TYPE_BUDGETS value ("" when flat) and
	// BudgetTable the table it selected. Together with the per-question
	// budgets these make a run's retrieval configuration readable off the
	// result file instead of inferred from the code that happened to be
	// checked out when it ran.
	BudgetMode  string         `json:"budget_mode"`
	BudgetTable map[string]int `json:"budget_table,omitempty"`
	// ScoreCombination and TemporalIndex are the store config the arm ran
	// with (SHMEM_BENCH_FUSION, SHMEM_BENCH_NO_TEMPORAL). ScoreCombination is
	// recorded verbatim, so "" means the library default: rank fusion when the
	// embedding index contributes, max otherwise.
	ScoreCombination string `json:"score_combination"`
	TemporalIndex    bool   `json:"temporal_index"`
	// QuestionFilter is set when the run covered an explicit id list rather
	// than the whole corpus. Absent means a full run; present means this
	// accuracy describes a subset and must not be ranked against one that
	// does not carry the same digest.
	QuestionFilter *filterInfo `json:"question_filter,omitempty"`
	// PromptSet is the QA prompt text the run used (SHMEM_QA_PROMPT_FILE, or
	// the compiled defaults). Two runs that differ only here measured
	// different prompts, and must not be ranked or resumed as one.
	PromptSet   promptInfo            `json:"prompt_set"`
	PerQuestion []StudyQuestionResult `json:"per_question"`
}

type StudyTypeResult struct {
	Count        int     `json:"count"`
	Accuracy     float64 `json:"accuracy"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
}

type StudyQuestionResult struct {
	QuestionID      string  `json:"question_id"`
	QuestionType    string  `json:"question_type"`
	GroundTruth     string  `json:"ground_truth"`
	GeneratedAnswer string  `json:"generated_answer"`
	QACorrect       bool    `json:"qa_correct"`
	QALatencyMs     float64 `json:"qa_latency_ms"`
	JudgeLatencyMs  float64 `json:"judge_latency_ms"`
	Recall          float64 `json:"recall"`
	// Budget is the retrieval budget this question ran with. Per-question
	// because a per-type table gives different questions different budgets,
	// so a single run-level number could not describe the run.
	Budget int `json:"budget"`
	// ClassifiedType is the QuestionType qa.ClassifyQuestion chose, recorded
	// only on the ask arm (the other arms use the gold label, QuestionType,
	// mapped). Comparing the two reads classifier accuracy off a result file.
	ClassifiedType string `json:"classified_type,omitempty"`
	// Classifier names what chose ClassifiedType (ask arm only).
	Classifier string `json:"classifier,omitempty"`
	// Ask arm only: the retrieval arm (SHMEM_TEST_RETRIEVAL_ARM) and the
	// facts in the prompt, in prompt order.
	RetrievalArm string   `json:"retrieval_arm,omitempty"`
	FactIDs      []string `json:"fact_ids,omitempty"`
	// JudgeFallback marks a verdict that came from string matching after a
	// failed judge call. It is persisted so a resumed run still fails on it.
	JudgeFallback bool `json:"judge_fallback,omitempty"`
	// RawResponse is the reader's whole reply before answer extraction,
	// recorded only under SHMEM_TEST_LOG_RAW=1 (GeneratedAnswer is the
	// extracted answer the judge reads).
	RawResponse string `json:"raw_response,omitempty"`
}

// shmemOffMode reports whether the harness should bypass retrieval and pass
// empty context to the QA model. Used to compute the shmem-off baseline:
// "what does Claude score on LongMemEval with NO memory at all?"
//
// Set SHMEM_TEST_STUDY_NO_CONTEXT=1 to enable. The model still sees the question,
// the question date, and the standard QA system prompt — only the retrieved
// facts slot is empty. This isolates "value of retrieval" from "value of the
// QA prompt / scoring harness."
func shmemOffMode() bool {
	v := os.Getenv("SHMEM_TEST_STUDY_NO_CONTEXT")
	return v == "1" || strings.EqualFold(v, "true")
}

// fullContextMode reports whether the harness should bypass retrieval and pass
// the question's ENTIRE haystack to the QA model. This is the long-context
// baseline: "what does the model score if you just paste the whole history in?"
//
// Set SHMEM_TEST_STUDY_FULL_CONTEXT=1 to enable. It is the other end of the
// axis from shmemOffMode: empty context, retrieved context, whole transcript.
// The prompt scaffolding is identical in all three, so the only variable is
// what occupies the context slot.
//
// Note the dataset choice does the real work here. Against the oracle corpus
// the haystack is already filtered to the sessions holding the answer (~2 per
// question), so this arm is close to a cheat. The honest comparison is the
// _s variant, where the haystack is that user's whole history (~48 sessions,
// ~120k tokens) and the model has to find the answer in it.
func fullContextMode() bool {
	v := os.Getenv("SHMEM_TEST_STUDY_FULL_CONTEXT")
	return v == "1" || strings.EqualFold(v, "true")
}

// askMode reports whether each question should be answered through the
// production path, qa.Pipeline.Ask, rather than the hand-assembled
// Recall + FormatContext + BuildPrompt(concise) path the other arms share.
//
// Set SHMEM_TEST_STUDY_ASK=1 to enable. The fixed-cap arm is a stable floor:
// it uses the dataset's gold question type and a flat budget, so it never
// exercises the question classifier, the per-type budgets, time-window
// filtering, read-time downweighting, the context budget, or the chat prompt.
// This arm runs all of those, so the gap between the two is a measured number
// rather than an assumption.
func askMode() bool {
	v := os.Getenv("SHMEM_TEST_STUDY_ASK")
	return v == "1" || strings.EqualFold(v, "true")
}

// armMode names the arm a run measured, so a no-context result cannot be
// read as a retrieval one that happened to find nothing.
func armMode() string {
	switch {
	case shmemOffMode():
		return "no_context"
	case fullContextMode():
		return "full_context"
	case askMode():
		return "ask"
	}
	return "retrieval"
}

// checkArmFlags refuses arm combinations that cannot mean anything: the arm
// switches select what fills the context slot, so two at once would have the
// run silently pick one. It also refuses the ask arm on the batch path,
// which submits prebuilt prompts to the Batch API and so cannot run Ask
// (Ask builds its prompt and calls the model in one step).
func checkArmFlags(models []ModelEntry) error {
	var set []string
	if shmemOffMode() {
		set = append(set, "SHMEM_TEST_STUDY_NO_CONTEXT")
	}
	if fullContextMode() {
		set = append(set, "SHMEM_TEST_STUDY_FULL_CONTEXT")
	}
	if askMode() {
		set = append(set, "SHMEM_TEST_STUDY_ASK")
	}
	if len(set) > 1 {
		return fmt.Errorf("arm flags are mutually exclusive, but %s are all set", strings.Join(set, ", "))
	}
	if askMode() && chronoMode() {
		return fmt.Errorf("SHMEM_TEST_STUDY_CHRONO reorders the hand-assembled facts; the ask arm's ordering is Ask's own, so the two cannot combine")
	}
	if askMode() && chatPromptMode() {
		return fmt.Errorf("SHMEM_TEST_STUDY_CHAT_PROMPT selects the chat prompt for the hand-assembled arms; the ask arm always uses it, so the switch means nothing there")
	}
	if noTimeFilterMode() && !askMode() {
		return fmt.Errorf("SHMEM_TEST_STUDY_NO_TIME_FILTER skips qa.Pipeline.Ask's time-filtered recall; only the ask arm calls Ask, so set SHMEM_TEST_STUDY_ASK=1 with it")
	}
	if askMode() {
		for _, m := range models {
			if m.Batch && m.Provider == "anthropic" {
				return fmt.Errorf("model %s has \"batch\": true, but the ask arm cannot run on the Batch API: "+
					"qa.Pipeline.Ask builds the prompt and calls the model itself; use \"batch\": false", m.Name)
			}
		}
	}
	return nil
}

// describeArm is the preflight's one-line statement of what the run measures.
func describeArm() string {
	switch armMode() {
	case "no_context":
		return "no_context (empty context slot)"
	case "full_context":
		return "full_context (whole haystack in the prompt)"
	case "ask":
		return "ask (qa.Pipeline.Ask: classifier, per-type budgets, time windows, chat prompt)"
	}
	return "retrieval (fixed-cap: Recall + FormatContext + concise prompt, gold question type)"
}

// askOutcome is one question answered through qa.Pipeline.Ask.
type askOutcome struct {
	QA     qaOutcome
	Facts  []types.Fact // the facts Ask consulted, in prompt order
	Recall float64
	// Budget is the retrieval budget Ask resolved for the classified type.
	Budget         int
	ClassifiedType string
	Classifier     string
	RetrievalMs    float64
	// TimeFiltered: Ask answered from its time-filtered recall.
	TimeFiltered bool
	// RetrievalArm is SHMEM_TEST_RETRIEVAL_ARM; FactIDs the facts in the
	// prompt, in prompt order.
	RetrievalArm string
	FactIDs      []string
}

// runAsk answers one question the way `shmem ask` does: a pipeline over the
// question's prebuilt store, the question date as "now", and maxFacts left
// unset so the per-type budget routes.
func runAsk(dbPath string, item longMemEvalItem, qaLLM llm.LLM) (askOutcome, error) {
	var out askOutcome
	memDB, err := db.NewMemoryDB(dbPath, llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		return out, fmt.Errorf("open store: %w", err)
	}
	defer memDB.Close()
	return askWithDB(memDB, item, qaLLM)
}

func askWithDB(memDB *db.MemoryDB, item longMemEvalItem, qaLLM llm.LLM) (askOutcome, error) {
	var out askOutcome
	// parseLMEDate already falls back to time.Now() on an empty or
	// malformed date.
	now := parseLMEDate(item.QuestionDate)

	// The retrieval arm (SHMEM_TEST_RETRIEVAL_ARM) picks Ask's Experiment.
	a, askErr := askProductionTyped(memDB, qaLLM, item.Question, now, lmeGoldRoute(item.QuestionType))
	res := a.Res
	out.ClassifiedType = string(res.QuestionType)
	out.TimeFiltered = a.TimeFiltered
	out.Classifier = a.Classifier
	out.Budget = a.Budget
	out.RetrievalMs = res.RetrievalMs
	out.RetrievalArm = a.Arm
	out.FactIDs = res.FactIDs
	out.QA = qaOutcome{Prompt: a.Prompt, Raw: a.Raw, Answer: a.Answer, LatencyMs: res.SynthesisMs}

	// Ask returns ids only, so rebuild the facts from the store for the
	// trace and the session-set recall. Content is the stored text; Ask may
	// have sliced an oversized fact down for the prompt, which qa_prompt shows.
	for _, id := range res.FactIDs {
		f, err := memDB.Store.Get(types.FactID(id))
		if err != nil || f == nil {
			continue
		}
		out.Facts = append(out.Facts, *f)
	}
	out.Recall = sessionRecall(item, out.Facts)

	if errors.Is(askErr, llm.ErrOutputBudgetExhausted) {
		// Scored as an empty answer, not dropped: see runQA.
		out.QA.Answer = ""
		out.QA.Note = qaNoteBudgetExhausted
		return out, nil
	}
	if askErr != nil {
		return out, fmt.Errorf("ask: %w", askErr)
	}
	return out, nil
}

// chronoMode reports whether retrieved facts should be sorted by timestamp
// before they reach the prompt.
//
// FormatContext groups facts into date and session blocks in the order it
// first sees each date, so the ORDER facts arrive in becomes the order the
// model reads the history. Retrieval returns them by relevance, which means a
// recalled history can jump backwards and forwards in time; the long-context
// arm feeds them chronologically because that is how the transcript is stored.
// At comparable fact counts the long-context arm scores higher on questions
// that span sessions, and this switch exists to find out how much of that is
// ordering rather than content.
//
// Set SHMEM_TEST_STUDY_CHRONO=1 to enable.
func chronoMode() bool {
	v := os.Getenv("SHMEM_TEST_STUDY_CHRONO")
	return v == "1" || strings.EqualFold(v, "true")
}

// chatPromptMode reports whether the hand-assembled arms should build the
// prompt the way the chat path does (BuildPrompt concise=false) instead of
// the benchmark's concise=true. qa.Pipeline.Ask always uses the chat prompt,
// so this switch isolates that one difference between the ask arm and the
// fixed-cap arm while keeping the gold question type and the flat budget.
//
// Set SHMEM_TEST_STUDY_CHAT_PROMPT=1 to enable.
func chatPromptMode() bool {
	v := os.Getenv("SHMEM_TEST_STUDY_CHAT_PROMPT")
	return v == "1" || strings.EqualFold(v, "true")
}

// noTimeFilterMode reports whether the ask arm should skip the
// time-filtered recall qa.Pipeline.Ask tries first when the question
// carries a time phrase, so every question recalls the plain
// keyword-ranked set the fixed-cap arm uses. Ask arm only.
//
// Set SHMEM_TEST_STUDY_NO_TIME_FILTER=1 to enable.
func noTimeFilterMode() bool {
	v := os.Getenv("SHMEM_TEST_STUDY_NO_TIME_FILTER")
	return v == "1" || strings.EqualFold(v, "true")
}

// sortChronologically orders facts oldest-first, leaving equal timestamps in
// their retrieved order so relevance still breaks ties within a session.
func sortChronologically(facts []types.Fact) []types.Fact {
	out := make([]types.Fact, len(facts))
	copy(out, facts)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Timestamp.Before(out[j].Timestamp)
	})
	return out
}

// allFactsForItem converts every turn of every haystack session into facts, in
// the same shape buildDBForItem inserts them, so the long-context arm differs
// from the retrieval arm only in WHICH facts reach the prompt — not how they
// are rendered.
func allFactsForItem(item longMemEvalItem) []types.Fact {
	var facts []types.Fact
	for i, sessionID := range item.HaystackSessionIDs {
		if i >= len(item.HaystackSessions) || i >= len(item.HaystackDates) {
			break
		}
		timestamp := parseLMEDate(item.HaystackDates[i])
		for turnIdx, turn := range item.HaystackSessions[i] {
			source := types.SourceUser
			if turn.Role == "assistant" {
				source = types.SourceLLM
			}
			facts = append(facts, types.Fact{
				Content:   fmt.Sprintf("[%s] %s", turn.Role, turn.Content),
				Source:    source,
				Timestamp: timestamp,
				Metadata: map[string]string{
					"session_id": sessionID,
					"turn_idx":   fmt.Sprintf("%d", turnIdx),
				},
			})
		}
	}
	return facts
}

// stratifiedSample draws n items spread proportionally across question types.
// A head slice is not a small version of this benchmark: the dataset is grouped
// by type, so items[:20] is 20 temporal-reasoning questions and nothing else.
// Selection is deterministic — every arm of an ablation must see the same
// questions for the comparison to mean anything.
func stratifiedSample(items []longMemEvalItem, n int) []longMemEvalItem {
	if n >= len(items) {
		return items
	}

	byType := make(map[string][]longMemEvalItem)
	var order []string
	for _, it := range items {
		if _, seen := byType[it.QuestionType]; !seen {
			order = append(order, it.QuestionType)
		}
		byType[it.QuestionType] = append(byType[it.QuestionType], it)
	}
	sort.Strings(order)

	// Largest-remainder allocation, so the sample is EXACTLY n.
	//
	// Rounding each type independently does not add up: six types each rounded
	// to nearest, plus a floor of 1 for rare types, returned more than the n
	// asked for. That matters beyond tidiness -- "I limited the run to 20" was
	// being used as a stand-in for an explicit id list when deciding whether a
	// run is small enough to write verbatim traces for, and an unbounded
	// sample cannot carry that argument.
	type alloc struct {
		qt   string
		size int
		take int
		rem  float64
	}
	allocs := make([]*alloc, 0, len(order))
	assigned := 0
	for _, qt := range order {
		size := len(byType[qt])
		exact := float64(n) * float64(size) / float64(len(items))
		take := int(math.Floor(exact))
		// Keep rare types represented, but only when there is room for one of
		// each; below that, honouring n wins and the shortfall is reported.
		if take < 1 && n >= len(order) {
			take = 1
		}
		if take > size {
			take = size
		}
		assigned += take
		allocs = append(allocs, &alloc{qt: qt, size: size, take: take, rem: exact - math.Floor(exact)})
	}

	// Hand out the leftover to the largest fractional remainders first.
	for assigned < n {
		best := -1
		for i, a := range allocs {
			if a.take >= a.size {
				continue
			}
			if best == -1 || a.rem > allocs[best].rem {
				best = i
			}
		}
		if best == -1 {
			break // every group exhausted
		}
		allocs[best].take++
		allocs[best].rem = -1 // one extra per group per pass, then re-compete
		assigned++
	}

	// The >=1 floor can overshoot; take back from the biggest allocations.
	for assigned > n {
		best := -1
		for i, a := range allocs {
			if a.take <= 1 {
				continue
			}
			if best == -1 || a.take > allocs[best].take {
				best = i
			}
		}
		if best == -1 {
			break
		}
		allocs[best].take--
		assigned--
	}

	out := make([]longMemEvalItem, 0, assigned)
	for _, a := range allocs {
		group := byType[a.qt]
		if a.take == 0 {
			continue
		}
		// Even stride through the group rather than its head, so the sample
		// isn't biased toward whatever ordering the corpus happens to carry.
		stride := float64(len(group)) / float64(a.take)
		for k := 0; k < a.take; k++ {
			out = append(out, group[int(float64(k)*stride)])
		}
	}
	return out
}

// --- Prebuilt DB cache ---

// prebuiltDB is one question's store. buildOrOpenAllDBs, in
// study_db_cache_test.go, fills these from temp dirs or from the
// STUDY_DB_CACHE store cache.
type prebuiltDB struct {
	DBPath   string
	NumFacts int
}

// --- Resume support ---

// loadExistingResults reads answers from a previous run of the same model so
// an interrupted arm can continue instead of paying for every question again.
//
// It refuses to resume across a corpus change. The saved answers are kept
// verbatim and the file is rewritten stamped with the CURRENT corpus, so
// resuming a run whose first half read a different corpus would silently
// publish one accuracy over two different haystacks, labelled as one. A
// pre-corpus-key file (anything written before results recorded a digest) is
// unknown rather than matching, and is treated the same way.
func loadExistingResults(t *testing.T, path string) map[string]StudyQuestionResult {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	var existing StudyModelResult
	if err := json.Unmarshal(data, &existing); err != nil {
		return nil
	}
	if len(existing.PerQuestion) == 0 {
		return nil
	}

	if existing.Corpus.Digest != loadedCorpus.Digest {
		was := existing.Corpus.Digest
		if was == "" {
			was = "unrecorded (written before results carried a corpus)"
		}
		t.Fatalf("refusing to resume %s: it holds %d answers measured against a different corpus\n"+
			"  on disk: %s\n"+
			"  now:     %s (%s)\n"+
			"Delete the file to start this arm over, or point LONGMEMEVAL_PATH at the original corpus.",
			path, len(existing.PerQuestion), was, loadedCorpus.Digest, loadedCorpus.Name)
	}

	// Same rule for the prompt text: resumed answers were produced by the
	// prompt on disk, so resuming under another one publishes a blend. A file
	// from before results carried a prompt set can only have used compiled
	// defaults, so it resumes under the defaults and nothing else.
	now := activePromptInfo()
	was := existing.PromptSet.Digest
	if was == "" && len(now.Overridden) == 0 {
		was = now.Digest
	}
	if was != now.Digest {
		if was == "" {
			was = "unrecorded (written before results carried a prompt set)"
		}
		t.Fatalf("refusing to resume %s: it holds %d answers produced by different QA prompts\n"+
			"  on disk: %s\n"+
			"  now:     %s\n"+
			"Delete the file to start this arm over, or set SHMEM_QA_PROMPT_FILE to the original prompts.",
			path, len(existing.PerQuestion), was, now.Digest)
	}

	results := make(map[string]StudyQuestionResult, len(existing.PerQuestion))
	for _, q := range existing.PerQuestion {
		results[q.QuestionID] = q
	}
	return results
}

// requireAnswers fails the run when every question was dropped, so a
// model that answers nothing (retired, wrong id, bad key) can't pass with
// an accuracy of 0/0.
func requireAnswers(t *testing.T, name string, results []StudyQuestionResult) {
	t.Helper()
	if len(results) == 0 {
		t.Errorf("%s: no question was answered; see the dropped-question errors above", name)
	}
}

// --- Main study test ---

func TestLongMemEvalStudy(t *testing.T) {
	// First, before any API call: a malformed SHMEM_QA_PROMPT_FILE must stop
	// the run, not let it measure the compiled defaults under the variant's
	// name.
	requirePromptOverrides(t)

	// Arm flags next, also before any spend. The batch check needs the
	// config and runs again once it is loaded.
	if err := checkArmFlags(nil); err != nil {
		t.Fatalf("%v", err)
	}
	t.Logf("Arm: %s", describeArm())
	if askMode() {
		requireRetrievalArm(t)
	} else if os.Getenv(retrievalArmEnv) != "" {
		t.Fatalf("%s applies to the ask arm only (SHMEM_TEST_STUDY_ASK=1)", retrievalArmEnv)
	}

	// A study arm costs real money, so prove the retrieval configuration is
	// the one being claimed BEFORE spending it. A missing API key makes the
	// embedder nil and shmem falls back to keyword-only, which would quietly
	// bill a full run for a duplicate of the baseline arm.
	//
	// Scoped to the arms that actually retrieve: the no-context and
	// full-context arms never consult the index, so failing them over an
	// unavailable embedder blocks a run that could not have been affected
	// by it.
	retrieves := !shmemOffMode() && !fullContextMode()
	if retrieves {
		requireWorkingEmbedder(t)
		t.Logf("Score combination: %s", scoreCombinationLabel(benchMemoryConfig().ScoreCombination))
	} else {
		t.Logf("Ablation arm does not retrieve; skipping embedder preflight")
	}

	// Load config
	configPath := os.Getenv("STUDY_CONFIG")
	if configPath == "" {
		configPath = "study_config.json"
		if _, err := os.Stat(configPath); err != nil {
			configPath = filepath.Join("..", "benchmarks", "study_config.json")
		}
	}

	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Read study config %s: %v", configPath, err)
	}

	var cfg StudyConfig
	if err := json.Unmarshal(configData, &cfg); err != nil {
		t.Fatalf("Parse study config: %v", err)
	}

	if err := checkArmFlags(cfg.Models); err != nil {
		t.Fatalf("%v", err)
	}

	if cfg.MaxFacts <= 0 {
		cfg.MaxFacts = 50
	}
	// Same reasoning as the embedder preflight above: prove the configuration
	// before spending on it. A run that silently used a flat budget while the
	// operator believed it was per-type is not detectable after the fact --
	// which is exactly how the committed per-type numbers became
	// unreproducible from the code that claimed to produce them.
	t.Logf("Retrieval budget: %s", describeBudget(cfg.MaxFacts))
	if cfg.OutputDir == "" {
		cfg.OutputDir = "results/study"
	}

	// Load dataset
	items := loadLongMemEval(t)

	// SHMEM_TEST_QUESTION_IDS keeps the listed questions. Unlike
	// LONGMEMEVAL_ID_FILE below it does not quarantine the run: it is how a
	// retrieval arm runs only the questions its retrieval can change, into
	// that arm's own output directory, and resume stays on.
	if ids := loadQuestionIDs(t); ids != nil {
		kept := items[:0:0]
		for _, item := range items {
			if ids.want(item.QuestionID) {
				kept = append(kept, item)
			}
		}
		items = kept
		ids.requireSomeSelected(t)
	}

	// LONGMEMEVAL_ID_FILE restricts the run to an explicit list of question
	// ids, one per line. A prompt change needs a tight loop against the
	// questions it targets plus a control group, and paying for all 500 to see
	// 30 of them makes iteration cost more than it informs.
	//
	// A filtered run is quarantined: its own output dir (so it cannot
	// overwrite a full arm), resume disabled (so the change being tested is
	// actually re-measured rather than read back from the previous run), and
	// the id list stamped into the result file (so 30 questions can never be
	// ranked against 500).
	cfg.filter = loadQuestionFilter(t)
	if cfg.filter != nil {
		items = cfg.filter.apply(t, items)
		cfg.OutputDir = requireFilteredOutputDir(t, cfg.OutputDir)
		t.Logf("Filtered run: writing to %s", cfg.OutputDir)
	}
	// Before the DB prebuild below, so a misconfigured trace run fails in a
	// second rather than after building a store per question.
	requireTraceIsSafe(t, cfg.filter)

	// Created only now that cfg.OutputDir is final. Creating it earlier left
	// an empty directory from the config's output_dir behind on every
	// filtered run -- inside benchmarks/results/, which is committed.
	if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
		t.Fatalf("Create output dir: %v", err)
	}

	if cfg.MaxQuestions > 0 && cfg.MaxQuestions < len(items) {
		if cfg.Stratified {
			items = stratifiedSample(items, cfg.MaxQuestions)
			t.Logf("Stratified sample: %d/%d questions, proportional by type", len(items), 500)
		} else {
			// The dataset is grouped by question type, so a head slice is a
			// single-category sample, not a small version of the benchmark.
			t.Logf("Limiting to %d questions by file order — NOT representative; set \"stratified\": true for a comparable subsample", cfg.MaxQuestions)
			items = items[:cfg.MaxQuestions]
		}
	}

	// Pre-build all DBs once. Both ablation arms skip it: neither consults
	// the retrieval index, so building one would only cost time.
	var dbs []prebuiltDB
	switch {
	case shmemOffMode():
		t.Logf("SHMEM_TEST_STUDY_NO_CONTEXT=1: skipping DB prebuild (no retrieval)")
		dbs = make([]prebuiltDB, len(items))
	case fullContextMode():
		t.Logf("SHMEM_TEST_STUDY_FULL_CONTEXT=1: skipping DB prebuild (whole transcript goes to the model)")
		dbs = make([]prebuiltDB, len(items))
	default:
		dbs = buildOrOpenAllDBs(t, items)
	}

	// Create judge LLM — see the judgeModel constant doc for why.
	// 1024, not 512: the Sonnet-5 judge auto-engages reasoning on hard
	// LongMemEval prompts; 512 can be consumed by thinking tokens, producing
	// an empty/truncated verdict that gets dropped as an error.
	// Before the clients: they take their HTTP transport when built.
	finishUsage := installUsageMeter(t, "lme-"+armMode())
	judgeLLM, err := benchAnthropicJudge(judgeModel, 1024)
	if err != nil {
		t.Fatalf("Create judge LLM: %v", err)
	}
	preflightJudge(t, judgeLLM)

	// Run each model
	for _, model := range cfg.Models {
		t.Run(model.Name, func(t *testing.T) {
			runStudyModel(t, model, items, dbs, judgeLLM, cfg)
		})
	}

	// Generate comparison summary
	generateComparison(t, cfg)
	finishUsage(len(items))
}

// Design choice: the LongMemEval harness calls qa.FormatContext +
// qa.BuildPrompt + db.Recall directly instead of qa.Pipeline.Ask, and
// it never wired qa.Pipeline.Classifier. Keeping the benchmark on the
// fixed-cap path lets us regression-check production wiring against a
// stable floor (May 2026 Sonnet 4.6 = 89.0%).
//
// The ask arm (SHMEM_TEST_STUDY_ASK=1, see askMode) is the complement: it
// runs qa.Pipeline.Ask itself, so the gap between the floor and the
// production path is measured rather than assumed.
//
// A consequence worth stating plainly, because it was easy to misread:
// this harness never exercised the memory-relevance classifier, so no
// LongMemEval number has ever measured that gate — including the 93.4%
// in PR #174, which was read at the time as validating the wiring.
// Removing the gate likewise cannot move this benchmark; its value here
// is proving the removal disturbed nothing else.
// completedOnly filters a pre-allocated, concurrently-written results slice
// down to entries a goroutine has actually written (QuestionID != ""). It
// must NOT be replaced with a results[:n] prefix slice: goroutines complete
// out of order (up to `concurrency` in flight), so an atomic completion
// COUNT does not guarantee indices [0,n) are all filled — a slow straggler
// can leave a gap while faster later-index goroutines have already written
// past it.
func completedOnly(results []StudyQuestionResult) []StudyQuestionResult {
	out := make([]StudyQuestionResult, 0, len(results))
	for _, r := range results {
		if r.QuestionID != "" {
			out = append(out, r)
		}
	}
	return out
}

func runStudyModel(t *testing.T, model ModelEntry, items []longMemEvalItem,
	dbs []prebuiltDB, judgeLLM llm.LLM, cfg StudyConfig) {

	// Resolve API key from env var name
	apiKey := ""
	if model.APIKey != "" {
		apiKey = os.Getenv(model.APIKey)
		if apiKey == "" {
			t.Skipf("Skipping %s: env var %s not set", model.Name, model.APIKey)
		}
	}

	outputPath := filepath.Join(cfg.OutputDir, model.Name+".json")

	// Resume: load existing results
	existingResults := loadExistingResults(t, outputPath)
	resumeCount := len(existingResults)
	if resumeCount > 0 {
		t.Logf("Resuming %s: %d questions already done", model.Name, resumeCount)
	}

	if cfg.filter != nil {
		// Resuming a filtered run defeats it. The loop is "change something,
		// re-ask these ids, compare" -- and a resumed id returns the previous
		// run's answer, so the change under test is never measured.
		protectExistingResult(t, outputPath)
		existingResults = nil
		resumeCount = 0
		t.Logf("Question filter active: resume DISABLED, all %d listed questions will be re-asked", len(items))
	}

	modelStart := time.Now()

	// Batch API path (Anthropic only)
	if model.Batch && model.Provider == "anthropic" {
		runStudyModelBatch(t, model, items, dbs, cfg,
			outputPath, existingResults, resumeCount, modelStart, apiKey)
		return
	}

	// Create QA LLM
	qaMaxTokens := model.MaxTokens
	if qaMaxTokens <= 0 {
		qaMaxTokens = 2048
	}
	qaLLM, err := benchNewLLM(llm.ProviderConfig{
		Provider:  model.Provider,
		Model:     model.Model,
		BaseURL:   model.BaseURL,
		APIKey:    apiKey,
		MaxTokens: qaMaxTokens,
		ExtraBody: model.ExtraBody,
	}, "reader")
	if err != nil {
		t.Fatalf("Create QA LLM for %s: %v", model.Name, err)
	}

	// Determine concurrency
	concurrency := 1
	if model.Concurrency > 0 {
		concurrency = model.Concurrency
	} else if cfg.Concurrency > 0 {
		concurrency = cfg.Concurrency
	}

	if concurrency <= 1 {
		// Sequential path (original behavior)
		runStudyModelSequential(t, model, items, dbs, qaLLM, judgeLLM, cfg,
			outputPath, existingResults, resumeCount, modelStart)
		return
	}

	// Created here, not above the dispatch: the sequential and batch paths
	// build their own, and announcing the trace directory twice for one run
	// reads like two runs.
	tracer, traceCtx := newTraceContext(t, model, cfg, "parallel")

	// --- Parallel path ---
	t.Logf("Running %s with concurrency=%d", model.Name, concurrency)

	// Phase 1: Pre-compute retrieval serially (fast, needs MemoryDB per question)
	type workItem struct {
		idx         int
		item        longMemEvalItem
		facts       []types.Fact
		recall      float64
		groundTruth string
		// budget is 0 for the no-context and full-context arms: neither
		// retrieves, so no budget was applied and recording one would
		// misdescribe the run.
		budget int
		// trace is nil unless tracing is enabled; every method on it is a
		// no-op on nil, so the paths below need no branches.
		trace *questionTrace
		// dbPath is set on the ask arm, whose retrieval happens inside Ask
		// and so in phase 2 rather than here.
		dbPath string
	}

	var work []workItem
	var skippedResults []StudyQuestionResult

	noCtx := shmemOffMode()
	if noCtx {
		t.Logf("  SHMEM_TEST_STUDY_NO_CONTEXT=1: bypassing retrieval, sending empty context to QA")
	}
	fullCtx := fullContextMode()
	if fullCtx {
		t.Logf("  SHMEM_TEST_STUDY_FULL_CONTEXT=1: bypassing retrieval, sending the whole transcript to QA")
	}
	chrono := chronoMode()
	if chrono {
		t.Logf("  SHMEM_TEST_STUDY_CHRONO=1: sorting retrieved facts oldest-first before the prompt")
	}
	if chatPromptMode() {
		t.Logf("  SHMEM_TEST_STUDY_CHAT_PROMPT=1: building the chat prompt (concise=false) instead of the benchmark prompt")
	}
	ask := askMode()
	if ask {
		t.Logf("  SHMEM_TEST_STUDY_ASK=1: answering through qa.Pipeline.Ask")
	}
	if noTimeFilterMode() {
		t.Logf("  SHMEM_TEST_STUDY_NO_TIME_FILTER=1: Ask skips its time-filtered recall")
	}

	for i, item := range items {
		if existing, ok := existingResults[item.QuestionID]; ok {
			skippedResults = append(skippedResults, existing)
			continue
		}

		if ask {
			// Budget unknown until Ask classifies; recordAsk fills it in.
			work = append(work, workItem{
				idx:         i,
				item:        item,
				groundTruth: item.answerString(),
				trace:       startTrace(tracer, traceCtx, item, 0),
				dbPath:      dbs[i].DBPath,
			})
			continue
		}

		if noCtx {
			// shmem-off baseline: no retrieval at all. Facts is empty, recall is 0.
			tr := startTrace(tracer, traceCtx, item, 0)
			tr.recordRetrieval(item, nil, nil, 0, 0)
			work = append(work, workItem{
				idx:         i,
				item:        item,
				facts:       nil,
				recall:      0,
				groundTruth: item.answerString(),
				trace:       tr,
			})
			continue
		}

		if fullCtx {
			all := allFactsForItem(item)
			tr := startTrace(tracer, traceCtx, item, 0)
			// Synthetic result: the ablation arms never rank, so scores are
			// nil and readers must treat them as unknown rather than zero.
			tr.recordRetrieval(item, all, nil, 1, 0)
			work = append(work, workItem{
				idx:         i,
				item:        item,
				facts:       all,
				recall:      1, // every gold turn is present by construction
				groundTruth: item.answerString(),
				trace:       tr,
			})
			continue
		}

		memDB, err := db.NewMemoryDB(dbs[i].DBPath, llm.NewMockLLM(), benchMemoryConfig())
		if err != nil {
			t.Logf("WARN: skip q%d (load failed: %v)", i, err)
			continue
		}

		result, recallResult := evaluateRetrieval(memDB, item, cfg.MaxFacts)
		memDB.Close()

		retrieved := recallResult.Facts
		if chrono {
			retrieved = sortChronologically(retrieved)
		}

		tr := startTrace(tracer, traceCtx, item, result.Budget)
		// Scores are aligned to Recall's ORDER. The chrono arm re-sorts the
		// facts, so after that the alignment is gone and reporting the scores
		// anyway would attribute each one to the wrong fact -- worse than
		// reporting none, because it looks authoritative. nil means unknown.
		// This build's Recall reports no scores; nil means unknown.
		var traceScores []float64
		tr.recordRetrieval(item, retrieved, traceScores, result.Recall, result.LatencyMs)

		work = append(work, workItem{
			idx:         i,
			item:        item,
			facts:       retrieved,
			recall:      result.Recall,
			groundTruth: item.answerString(),
			budget:      result.Budget,
			trace:       tr,
		})
	}

	t.Logf("  Retrieval done: %d questions to process, %d resumed", len(work), len(skippedResults))

	// Phase 2: Parallel QA + judge
	results := make([]StudyQuestionResult, len(work))
	var completed int64
	var consecutiveFailures int64

	sem := make(chan struct{}, concurrency)

	// Rate limiting: token-bucket style with minimum interval
	var rateLimiter <-chan time.Time
	if model.MaxRPM > 0 {
		interval := time.Minute / time.Duration(model.MaxRPM)
		rateLimiter = time.Tick(interval)
		t.Logf("  Rate limiting to %d RPM", model.MaxRPM)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex // protects incremental saves

	for i, w := range work {
		if atomic.LoadInt64(&consecutiveFailures) >= 20 {
			fmt.Fprintf(os.Stderr, "  [%s] ABORTING: 20+ consecutive failures\n", model.Name)
			break
		}

		// Rate limit
		if rateLimiter != nil {
			<-rateLimiter
		}

		wg.Add(1)
		go func(i int, w workItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			// QA
			var qaOut qaOutcome
			var qaErr error
			var classified, classifier, retrievalArmName string
			var factIDs []string
			if w.dbPath != "" {
				var a askOutcome
				a, qaErr = runAsk(w.dbPath, w.item, qaLLM)
				w.trace.recordAsk(w.item, a)
				qaOut, w.recall, w.budget, classified, classifier = a.QA, a.Recall, a.Budget, a.ClassifiedType, a.Classifier
				retrievalArmName, factIDs = a.RetrievalArm, a.FactIDs
			} else {
				qaOut, qaErr = runQA(
					w.item.Question, w.facts, qaLLM,
					w.item.QuestionType, w.item.QuestionDate,
				)
			}
			generated, qaLatency := qaOut.Answer, qaOut.LatencyMs
			w.trace.recordQA(qaOut, qaErr)

			if qaErr != nil {
				// Write the failed trace too: "the call errored" is itself
				// worth being able to read back.
				tracer.write(t, w.trace)
				// Leave results[i] zero-valued. completedOnly filters on
				// QuestionID != "", so an unwritten slot is simply absent
				// from the saved file and resume retries it — which is the
				// point: a scored failure would be permanent. See
				// answerQuestion's doc comment.
				atomic.AddInt64(&consecutiveFailures, 1)
				fmt.Fprintf(os.Stderr, "    [%s] q%d dropped: %v\n", model.Name, w.idx, qaErr)
				return
			}
			atomic.StoreInt64(&consecutiveFailures, 0)

			// Judge
			judgeOut := runJudge(
				w.item.Question, generated, w.groundTruth, judgeLLM, w.item.QuestionType,
			)
			correct, judgeLatency := judgeOut.Correct, judgeOut.LatencyMs
			w.trace.recordJudge(judgeOut)
			tracer.write(t, w.trace)
			fallback := isJudgeFallback(judgeOut.Rationale)
			if fallback {
				fmt.Fprintf(os.Stderr, "    [%s] q%d judge failed, scored by string match: %s\n", model.Name, w.idx, judgeOut.Rationale)
			}

			results[i] = StudyQuestionResult{
				QuestionID:      w.item.QuestionID,
				QuestionType:    w.item.QuestionType,
				GroundTruth:     w.groundTruth,
				GeneratedAnswer: generated,
				QACorrect:       correct,
				QALatencyMs:     qaLatency,
				JudgeLatencyMs:  judgeLatency,
				Recall:          w.recall,
				Budget:          w.budget,
				ClassifiedType:  classified,
				Classifier:      classifier,
				RetrievalArm:    retrievalArmName,
				FactIDs:         factIDs,
				JudgeFallback:   fallback,
			}
			if logRawFromEnv() {
				results[i].RawResponse = qaOut.Raw
			}

			done := atomic.AddInt64(&completed, 1)
			if done%10 == 0 {
				// completedOnly filters results by QuestionID != "" rather than
				// slicing results[:done] — goroutines complete out of order (up
				// to `concurrency` in flight), so the atomic completion COUNT
				// does not guarantee indices [0,done) are all filled. A slow
				// straggler can leave a gap (zero-value placeholder, silently
				// counted as an incorrect answer) while faster later-index
				// goroutines have already written past it. Confirmed live
				// 2026-07-21: a mid-run save showed accuracy craters to 0-15%
				// over a stretch of the array that was actually just unfilled,
				// not really answered wrong — self-corrected only because the
				// FINAL save (after wg.Wait(), below) always uses the complete
				// results slice.
				completedResults := completedOnly(results)

				correct := 0
				for _, r := range skippedResults {
					if r.QACorrect {
						correct++
					}
				}
				for _, r := range completedResults {
					if r.QACorrect {
						correct++
					}
				}
				total := len(skippedResults) + len(completedResults)
				fmt.Fprintf(os.Stderr, "  [%s] %d/%d done (+%d new), QA=%.1f%%, elapsed=%.0fs\n",
					model.Name, total, len(items), done,
					float64(correct)/float64(max(total, 1))*100,
					time.Since(modelStart).Seconds())

				// Incremental save
				mu.Lock()
				allSoFar := append(append([]StudyQuestionResult{}, skippedResults...), completedResults...)
				saveStudyResults(t, outputPath, model, cfg, allSoFar, time.Since(modelStart))
				mu.Unlock()
			}
		}(i, w)
	}

	wg.Wait()
	totalTime := time.Since(modelStart)

	// Combine resumed + new results.
	//
	// completedOnly is NOT optional here, and the incremental save above
	// already knew that. `results` is pre-allocated at full length and
	// written by index, so any slot whose goroutine returned early — a
	// dropped QA call — is still a zero-valued struct. Writing the raw
	// slice persists those as rows with an empty question_id, which the
	// judge counts as wrong and resume counts as done.
	//
	// This was latent until QA failures started dropping questions:
	// previously every goroutine filled its slot unconditionally (with a
	// "NOT FOUND" result), so the raw slice was always complete. The first
	// run after that change put 267 empty rows in gemini-3.1-pro.json and
	// reported 40.4% for a model that was scoring 86.7% on the questions it
	// actually answered.
	allResults := append(skippedResults, completedOnly(results)...)

	// Final save
	saveStudyResults(t, outputPath, model, cfg, allResults, totalTime)

	requireAnswers(t, model.Name, allResults)

	// Print summary
	qaCorrect := 0
	var totalQALatency float64
	for _, r := range allResults {
		if r.QACorrect {
			qaCorrect++
		}
		totalQALatency += r.QALatencyMs
	}
	t.Logf("%s: accuracy=%.1f%% (%d/%d), avg_qa_latency=%.0fms, total=%.0fs",
		model.Name,
		float64(qaCorrect)/float64(len(allResults))*100, qaCorrect, len(allResults),
		totalQALatency/float64(max(len(allResults), 1)),
		totalTime.Seconds())
	reportJudgeFallbacks(t, model.Name, allResults)
}

// reportJudgeFallbacks fails the run when any verdict, including ones
// resumed from an earlier run, came from string matching after a failed
// judge call. Resuming does not re-judge them.
func reportJudgeFallbacks(t *testing.T, modelName string, results []StudyQuestionResult) {
	t.Helper()
	n := 0
	for _, r := range results {
		if r.JudgeFallback {
			n++
		}
	}
	failOnJudgeFallbacks(t, modelName, n)
}

// runStudyModelSequential is the original sequential path for concurrency=1.
func runStudyModelSequential(t *testing.T, model ModelEntry, items []longMemEvalItem,
	dbs []prebuiltDB, qaLLM llm.LLM, judgeLLM llm.LLM, cfg StudyConfig,
	outputPath string, existingResults map[string]StudyQuestionResult,
	resumeCount int, modelStart time.Time) {

	allResults := make([]StudyQuestionResult, 0, len(items))
	consecutiveFailures := 0
	const maxConsecutiveFailures = 20

	noCtx := shmemOffMode()
	if noCtx {
		t.Logf("Sequential %s: SHMEM_TEST_STUDY_NO_CONTEXT=1, bypassing retrieval (empty context)", model.Name)
	}
	fullCtx := fullContextMode()
	if fullCtx {
		t.Logf("Sequential %s: SHMEM_TEST_STUDY_FULL_CONTEXT=1, bypassing retrieval (whole transcript)", model.Name)
	}

	// Rate limiting: enforce minimum interval between QA calls
	var minInterval time.Duration
	if model.MaxRPM > 0 {
		minInterval = time.Minute / time.Duration(model.MaxRPM)
		t.Logf("Rate limiting %s to %d RPM (%.1fs between requests)", model.Name, model.MaxRPM, minInterval.Seconds())
	}
	lastQACall := time.Time{}

	tracer, traceCtx := newTraceContext(t, model, cfg, "sequential")

	for i, item := range items {
		// Check resume
		if existing, ok := existingResults[item.QuestionID]; ok {
			allResults = append(allResults, existing)
			continue
		}

		var result lmeResult
		var recallResult types.RecallResult
		if askMode() {
			// Retrieval happens inside Ask, below.
		} else if noCtx {
			// shmem-off baseline: no retrieval, no facts.
			result = lmeResult{
				QuestionID:       item.QuestionID,
				QuestionType:     item.QuestionType,
				AnswerSessionIDs: item.AnswerSessionIDs,
				Recall:           0,
			}
		} else if fullCtx {
			// long-context baseline: the whole transcript, no retrieval.
			result = lmeResult{
				QuestionID:       item.QuestionID,
				QuestionType:     item.QuestionType,
				AnswerSessionIDs: item.AnswerSessionIDs,
				Recall:           1,
			}
			recallResult = types.RecallResult{Facts: allFactsForItem(item)}
		} else {
			// Load prebuilt DB
			memDB, err := db.NewMemoryDB(dbs[i].DBPath, llm.NewMockLLM(), benchMemoryConfig())
			if err != nil {
				t.Logf("WARN: skip q%d (load failed: %v)", i, err)
				continue
			}

			// Retrieval
			result, recallResult = evaluateRetrieval(memDB, item, cfg.MaxFacts)
			memDB.Close()
		}

		groundTruth := item.answerString()

		tr := startTrace(tracer, traceCtx, item, result.Budget)
		if !askMode() {
			tr.recordRetrieval(item, recallResult.Facts, nil, result.Recall, result.LatencyMs)
		}

		// Rate limit: wait if needed before QA call
		if minInterval > 0 && !lastQACall.IsZero() {
			elapsed := time.Since(lastQACall)
			if elapsed < minInterval {
				time.Sleep(minInterval - elapsed)
			}
		}

		// QA
		lastQACall = time.Now()
		var qaOut qaOutcome
		var qaErr error
		var classified, classifier, retrievalArmName string
		var factIDs []string
		if askMode() {
			var a askOutcome
			a, qaErr = runAsk(dbs[i].DBPath, item, qaLLM)
			tr.recordAsk(item, a)
			qaOut, classified, classifier = a.QA, a.ClassifiedType, a.Classifier
			retrievalArmName, factIDs = a.RetrievalArm, a.FactIDs
			result.Recall, result.Budget = a.Recall, a.Budget
		} else {
			qaOut, qaErr = runQA(
				item.Question, recallResult.Facts, qaLLM,
				item.QuestionType, item.QuestionDate,
			)
		}
		generated, qaLatency := qaOut.Answer, qaOut.LatencyMs
		tr.recordQA(qaOut, qaErr)

		if qaErr != nil {
			tracer.write(t, tr)
			// Do NOT fall through and score this question — see
			// answerQuestion's doc comment. The question is left absent
			// from the results file so resume retries it next run.
			consecutiveFailures++
			fmt.Fprintf(os.Stderr, "  [%s] q%d dropped: %v\n", model.Name, i, qaErr)
			if consecutiveFailures >= maxConsecutiveFailures {
				fmt.Fprintf(os.Stderr, "  [%s] ABORTING: %d consecutive failures, skipping remaining questions\n",
					model.Name, maxConsecutiveFailures)
				break
			}
			continue
		}
		consecutiveFailures = 0

		// Judge
		judgeOut := runJudge(
			item.Question, generated, groundTruth, judgeLLM, item.QuestionType,
		)
		correct, judgeLatency := judgeOut.Correct, judgeOut.LatencyMs
		tr.recordJudge(judgeOut)
		tracer.write(t, tr)
		fallback := isJudgeFallback(judgeOut.Rationale)
		if fallback {
			fmt.Fprintf(os.Stderr, "    [%s] q%d judge failed, scored by string match: %s\n", model.Name, i, judgeOut.Rationale)
		}

		qr := StudyQuestionResult{
			QuestionID:      item.QuestionID,
			QuestionType:    item.QuestionType,
			GroundTruth:     groundTruth,
			GeneratedAnswer: generated,
			QACorrect:       correct,
			QALatencyMs:     qaLatency,
			JudgeLatencyMs:  judgeLatency,
			Recall:          result.Recall,
			Budget:          result.Budget,
			ClassifiedType:  classified,
			Classifier:      classifier,
			RetrievalArm:    retrievalArmName,
			FactIDs:         factIDs,
			JudgeFallback:   fallback,
		}
		if logRawFromEnv() {
			qr.RawResponse = qaOut.Raw
		}
		allResults = append(allResults, qr)

		// Progress (every 10 new questions)
		newCount := len(allResults) - resumeCount
		if newCount%10 == 0 {
			qaCorrect := 0
			for _, r := range allResults {
				if r.QACorrect {
					qaCorrect++
				}
			}
			fmt.Fprintf(os.Stderr, "  [%s] %d/%d done (+%d new), QA=%.1f%%, elapsed=%.0fs\n",
				model.Name, len(allResults), len(items), newCount,
				float64(qaCorrect)/float64(len(allResults))*100,
				time.Since(modelStart).Seconds())

			// Incremental save
			saveStudyResults(t, outputPath, model, cfg, allResults, time.Since(modelStart))
		}
	}

	totalTime := time.Since(modelStart)

	// Final save
	saveStudyResults(t, outputPath, model, cfg, allResults, totalTime)

	requireAnswers(t, model.Name, allResults)

	// Print summary
	qaCorrect := 0
	var totalQALatency float64
	for _, r := range allResults {
		if r.QACorrect {
			qaCorrect++
		}
		totalQALatency += r.QALatencyMs
	}
	t.Logf("%s: accuracy=%.1f%% (%d/%d), avg_qa_latency=%.0fms, total=%.0fs",
		model.Name,
		float64(qaCorrect)/float64(len(allResults))*100, qaCorrect, len(allResults),
		totalQALatency/float64(max(len(allResults), 1)),
		totalTime.Seconds())
	reportJudgeFallbacks(t, model.Name, allResults)
}

// --- Batch API path ---

// batchState persists batch IDs for crash recovery.
type batchState struct {
	QABatchID    string `json:"qa_batch_id,omitempty"`
	JudgeBatchID string `json:"judge_batch_id,omitempty"`
}

func loadBatchState(path string) batchState {
	data, err := os.ReadFile(path)
	if err != nil {
		return batchState{}
	}
	var s batchState
	json.Unmarshal(data, &s)
	return s
}

func saveBatchState(path string, s batchState) {
	data, _ := json.MarshalIndent(s, "", "  ")
	os.WriteFile(path, data, 0644)
}

// batchWorkItem holds pre-computed retrieval results for a question.
type batchWorkItem struct {
	idx         int
	item        longMemEvalItem
	facts       []types.Fact
	recall      float64
	groundTruth string
	qaPrompt    string
	// budget is 0 for the no-context and full-context arms; see workItem.
	budget int
	trace  *questionTrace
}

// runStudyModelBatch runs a model using the Anthropic Batch API (50% cheaper).
// Submits all QA prompts as a batch, polls for completion, then submits judge prompts.
func runStudyModelBatch(t *testing.T, model ModelEntry, items []longMemEvalItem,
	dbs []prebuiltDB, cfg StudyConfig,
	outputPath string, existingResults map[string]StudyQuestionResult,
	resumeCount int, modelStart time.Time, apiKey string) {

	if askMode() {
		// checkArmFlags refuses this before any spend; kept here so the path
		// itself can never run the wrong arm under the ask label.
		t.Fatalf("the ask arm cannot run on the Batch API (qa.Pipeline.Ask calls the model itself); set \"batch\": false")
	}
	t.Logf("Running %s in BATCH mode (Anthropic Batch API)", model.Name)

	client := anthropic.NewClient(llm.AnthropicClientOptions(apiKey)...)

	tracer, traceCtx := newTraceContext(t, model, cfg, "batch")

	batchStatePath := outputPath + ".batch"
	state := loadBatchState(batchStatePath)

	// Phase 1: Serial retrieval + prompt building
	var work []batchWorkItem
	var skippedResults []StudyQuestionResult

	noCtx := shmemOffMode()
	if noCtx {
		t.Logf("  SHMEM_TEST_STUDY_NO_CONTEXT=1: batch path bypassing retrieval (empty context)")
	}
	fullCtx := fullContextMode()
	if fullCtx {
		t.Logf("  SHMEM_TEST_STUDY_FULL_CONTEXT=1: batch path bypassing retrieval (whole transcript)")
	}

	for i, item := range items {
		if existing, ok := existingResults[item.QuestionID]; ok {
			skippedResults = append(skippedResults, existing)
			continue
		}

		var facts []types.Fact
		var recallScore float64
		var budget int
		var scores []float64
		var retrievalMs float64

		if noCtx {
			facts = nil
			recallScore = 0
		} else if fullCtx {
			facts = allFactsForItem(item)
			recallScore = 1
		} else {
			memDB, err := db.NewMemoryDB(dbs[i].DBPath, llm.NewMockLLM(), benchMemoryConfig())
			if err != nil {
				t.Logf("WARN: skip q%d (load failed: %v)", i, err)
				continue
			}

			result, recallResult := evaluateRetrieval(memDB, item, cfg.MaxFacts)
			memDB.Close()
			facts = recallResult.Facts
			recallScore = result.Recall
			budget = result.Budget
			retrievalMs = result.LatencyMs
		}

		// Shared with the other two paths: this block used to re-implement
		// buildQAPrompt, and two copies of a prompt builder is how two
		// execution paths end up measuring subtly different things.
		prompt, _ := buildQAPrompt(item.Question, item.QuestionType, item.QuestionDate, facts)

		tr := startTrace(tracer, traceCtx, item, budget)
		tr.recordRetrieval(item, facts, scores, recallScore, retrievalMs)
		if tr != nil {
			tr.QAPrompt = prompt
			// Written now, before the batch is submitted, so a run killed
			// during the poll loop still leaves the retrieval evidence on
			// disk. Phase 4 rewrites it with the answer and verdict.
			tracer.write(t, tr)
		}

		work = append(work, batchWorkItem{
			idx:         i,
			item:        item,
			facts:       facts,
			recall:      recallScore,
			groundTruth: item.answerString(),
			qaPrompt:    prompt,
			budget:      budget,
			trace:       tr,
		})
	}

	if len(work) == 0 {
		t.Logf("  All questions already answered, skipping batch")
		saveStudyResults(t, outputPath, model, cfg, skippedResults, time.Since(modelStart))
		return
	}

	t.Logf("  Retrieval done: %d questions to batch, %d resumed", len(work), len(skippedResults))

	// Phase 2: QA batch
	qaAnswers := make(map[string]string, len(work)) // questionID → answer

	if state.QABatchID != "" {
		t.Logf("  Resuming QA batch %s", state.QABatchID)
	} else {
		// Build QA batch requests
		qaMaxTokens := model.MaxTokens
		if qaMaxTokens <= 0 {
			qaMaxTokens = 2048
		}
		qaRequests := make([]anthropic.MessageBatchNewParamsRequest, len(work))
		for i, w := range work {
			qaRequests[i] = anthropic.MessageBatchNewParamsRequest{
				CustomID: "qa-" + w.item.QuestionID,
				Params: anthropic.MessageBatchNewParamsRequestParams{
					Model:     anthropic.Model(model.Model),
					MaxTokens: int64(qaMaxTokens),
					// Some Anthropic models (e.g. opus-4-7) reject explicit
					// temperature. anthropicSupportsTemperature returns false
					// for those; we omit the field and the server uses its default.
					Temperature: anthropicTemperature(model.Model, 0.0),
					Messages: []anthropic.MessageParam{
						anthropic.NewUserMessage(anthropic.NewTextBlock(w.qaPrompt)),
					},
				},
			}
		}

		t.Logf("  Submitting QA batch (%d requests)...", len(qaRequests))
		batch, err := client.Messages.Batches.New(context.Background(), anthropic.MessageBatchNewParams{
			Requests: qaRequests,
		})
		if err != nil {
			t.Fatalf("Submit QA batch: %v", err)
		}
		state.QABatchID = batch.ID
		saveBatchState(batchStatePath, state)
		t.Logf("  QA batch submitted: %s", batch.ID)
	}

	// Poll QA batch
	qaBatch := pollBatch(t, client, state.QABatchID, model.Name, "QA")

	// Collect QA results
	t.Logf("  Streaming QA results...")
	// Billed token counts, available ONLY on this path. The other two paths
	// go through llm.LLM.Generate, which returns text and no usage, so their
	// traces carry estimates and say so.
	qaUsage := make(map[string][2]int64, len(work))
	// Answers cut off at max_tokens, so their traces can say so: the other
	// paths learn this from llm.ErrOutputBudgetExhausted.
	qaTruncated := make(map[string]bool)
	stream := client.Messages.Batches.ResultsStreaming(context.Background(), qaBatch.ID, anthropic.MessageBatchResultsParams{})
	for stream.Next() {
		entry := stream.Current()
		if entry.Result.Type == "succeeded" {
			result := entry.Result.AsSucceeded()
			// Content[0] is not always the answer — see llm.FirstTextBlock.
			text := strings.TrimSpace(llm.FirstTextBlock(result.Message.Content))
			qaAnswers[entry.CustomID] = text
			qaUsage[entry.CustomID] = [2]int64{
				result.Message.Usage.InputTokens,
				result.Message.Usage.OutputTokens,
			}
			if result.Message.StopReason == anthropic.StopReasonMaxTokens {
				qaTruncated[entry.CustomID] = true
			}
		} else {
			t.Logf("  WARN: QA request %s: %s", entry.CustomID, entry.Result.Type)
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("Stream QA results: %v", err)
	}
	t.Logf("  QA batch complete: %d/%d succeeded", len(qaAnswers), len(work))

	// Extract answers
	qaExtracted := make(map[string]string, len(qaAnswers))
	for customID, rawResponse := range qaAnswers {
		qid := strings.TrimPrefix(customID, "qa-")
		// Find the question type for extraction
		for _, w := range work {
			if w.item.QuestionID == qid {
				questionType := mapQuestionType(w.item.QuestionType)
				qaExtracted[qid] = qa.StripCitations(qa.ExtractAnswer(rawResponse, questionType))
				break
			}
		}
	}

	// Phase 3: Judge batch
	// First, check which questions need LLM judging (quick match skips them)
	type judgeItem struct {
		questionID string
		prompt     string
	}
	var judgeWork []judgeItem
	judgeResults := make(map[string]bool)   // questionID → correct
	judgeFallbacks := make(map[string]bool) // questionID → scored by string match

	// A question missing from qaExtracted is one whose batch request errored
	// or expired. Drop it from `work` rather than judging a synthesised
	// "NOT FOUND" — the same trap the sync path had. Scoring it would be
	// permanent (resume skips anything already in the results file) and on
	// the _abs questions an abstention scores CORRECT, so a batch of
	// failures would read as a batch of right answers.
	kept := work[:0]
	for _, w := range work {
		if _, ok := qaExtracted[w.item.QuestionID]; !ok {
			t.Logf("  WARN: %s dropped (no batch result); resume will retry", w.item.QuestionID)
			continue
		}
		kept = append(kept, w)
	}
	if len(kept) < len(work) {
		t.Logf("  %d/%d questions dropped from this batch", len(work)-len(kept), len(work))
	}
	work = kept

	for _, w := range work {
		answer := qaExtracted[w.item.QuestionID]

		if matched, _ := quickJudgeMatch(answer, w.groundTruth); matched {
			judgeResults[w.item.QuestionID] = true
			continue
		}

		judgeWork = append(judgeWork, judgeItem{
			questionID: w.item.QuestionID,
			prompt:     buildJudgePrompt(w.item.Question, answer, w.groundTruth, w.item.QuestionType),
		})
	}

	t.Logf("  Judge: %d quick matches, %d need LLM judge", len(judgeResults), len(judgeWork))

	if len(judgeWork) > 0 {
		if state.JudgeBatchID != "" {
			t.Logf("  Resuming judge batch %s", state.JudgeBatchID)
		} else {
			judgeRequests := make([]anthropic.MessageBatchNewParamsRequest, len(judgeWork))
			for i, j := range judgeWork {
				judgeRequests[i] = anthropic.MessageBatchNewParamsRequest{
					CustomID: "judge-" + j.questionID,
					Params: anthropic.MessageBatchNewParamsRequestParams{
						Model:     anthropic.Model(judgeModel),
						MaxTokens: 1024, // 512 starves the Sonnet-5 judge's reasoning; see line ~269
						// Must check the JUDGE model's own temperature support,
						// not model.Model (the QA model under test) — reusing
						// the wrong one here is exactly the bug fixed
						// 2026-07-21 (see judgeModel's doc comment).
						Temperature: anthropicTemperature(judgeModel, 0.0),
						Messages: []anthropic.MessageParam{
							anthropic.NewUserMessage(anthropic.NewTextBlock(j.prompt)),
						},
					},
				}
			}

			t.Logf("  Submitting judge batch (%d requests)...", len(judgeRequests))
			batch, err := client.Messages.Batches.New(context.Background(), anthropic.MessageBatchNewParams{
				Requests: judgeRequests,
			})
			if err != nil {
				t.Fatalf("Submit judge batch: %v", err)
			}
			state.JudgeBatchID = batch.ID
			saveBatchState(batchStatePath, state)
			t.Logf("  Judge batch submitted: %s", batch.ID)
		}

		// Poll judge batch
		judgeBatch := pollBatch(t, client, state.JudgeBatchID, model.Name, "judge")

		// Collect judge results
		t.Logf("  Streaming judge results...")
		jStream := client.Messages.Batches.ResultsStreaming(context.Background(), judgeBatch.ID, anthropic.MessageBatchResultsParams{})
		for jStream.Next() {
			entry := jStream.Current()
			qid := strings.TrimPrefix(entry.CustomID, "judge-")
			if entry.Result.Type == "succeeded" {
				result := entry.Result.AsSucceeded()
				// Content[0] is not always the answer — see llm.FirstTextBlock.
				response := strings.TrimSpace(llm.FirstTextBlock(result.Message.Content))
				correct, _ := parseJudgeResponse(response, qaExtracted[qid], "")
				judgeResults[qid] = correct
			} else {
				// Fallback to string matching
				judgeFallbacks[qid] = true
				if answer, ok := qaExtracted[qid]; ok {
					for _, w := range work {
						if w.item.QuestionID == qid {
							judgeResults[qid] = evaluateAnswerStringMatch(answer, w.groundTruth)
							break
						}
					}
				}
			}
		}
		if err := jStream.Err(); err != nil {
			t.Fatalf("Stream judge results: %v", err)
		}
	}

	// Phase 4: Combine results
	var newResults []StudyQuestionResult
	for _, w := range work {
		answer := qaExtracted[w.item.QuestionID]
		correct := judgeResults[w.item.QuestionID]

		if w.trace != nil {
			raw := qaAnswers["qa-"+w.item.QuestionID]
			out := qaOutcome{
				Prompt: w.qaPrompt,
				Raw:    raw,
				Answer: answer,
			}
			if qaTruncated["qa-"+w.item.QuestionID] {
				out.Note = qaNoteBudgetExhausted
			}
			w.trace.recordQA(out, nil)
			if u, ok := qaUsage["qa-"+w.item.QuestionID]; ok {
				w.trace.recordBatchUsage(u[0], u[1])
			}
			// The batch path judges in bulk, so the per-question rationale
			// is not recoverable here the way it is on the other two paths;
			// record the verdict and say where it came from rather than
			// implying a rationale we do not have.
			w.trace.recordJudge(judgeOutcome{
				Correct: correct,
				Source:  "batch",
			})
			tracer.write(t, w.trace)
		}

		newResults = append(newResults, StudyQuestionResult{
			QuestionID:      w.item.QuestionID,
			QuestionType:    w.item.QuestionType,
			GroundTruth:     w.groundTruth,
			GeneratedAnswer: answer,
			QACorrect:       correct,
			Recall:          w.recall,
			Budget:          w.budget,
			JudgeFallback:   judgeFallbacks[w.item.QuestionID],
		})
	}

	allResults := append(skippedResults, newResults...)
	totalTime := time.Since(modelStart)

	saveStudyResults(t, outputPath, model, cfg, allResults, totalTime)

	// Clean up batch state file
	os.Remove(batchStatePath)

	requireAnswers(t, model.Name, allResults)

	// Print summary
	qaCorrect := 0
	for _, r := range allResults {
		if r.QACorrect {
			qaCorrect++
		}
	}
	t.Logf("%s (batch): accuracy=%.1f%% (%d/%d), total=%.0fs",
		model.Name,
		float64(qaCorrect)/float64(len(allResults))*100, qaCorrect, len(allResults),
		totalTime.Seconds())
	t.Logf("  QA batch: %s, Judge batch: %s",
		state.QABatchID, state.JudgeBatchID)
	t.Logf("  Succeeded: %d/%d QA, %d/%d judge",
		len(qaAnswers), len(work),
		len(judgeResults), len(work))
	t.Logf("  Batch API saves ~50%% vs synchronous pricing")
	reportJudgeFallbacks(t, model.Name, allResults)
}

// pollBatch polls an Anthropic batch until it reaches "ended" status.
func pollBatch(t *testing.T, client anthropic.Client, batchID, modelName, phase string) *anthropic.MessageBatch {
	pollInterval := 30 * time.Second
	start := time.Now()

	for {
		batch, err := client.Messages.Batches.Get(context.Background(), batchID, anthropic.MessageBatchGetParams{})
		if err != nil {
			t.Fatalf("Poll %s batch %s: %v", phase, batchID, err)
		}

		counts := batch.RequestCounts
		total := counts.Processing + counts.Succeeded + counts.Errored + counts.Canceled + counts.Expired

		fmt.Fprintf(os.Stderr, "  [%s] %s batch %s: %s (processing=%d, succeeded=%d, errored=%d, elapsed=%.0fs)\n",
			modelName, phase, batchID[:12], batch.ProcessingStatus,
			counts.Processing, counts.Succeeded, counts.Errored,
			time.Since(start).Seconds())

		if batch.ProcessingStatus == anthropic.MessageBatchProcessingStatusEnded {
			if counts.Errored > 0 || counts.Expired > 0 {
				t.Logf("  WARN: %s batch had %d errored, %d expired out of %d",
					phase, counts.Errored, counts.Expired, total)
			}
			return batch
		}

		time.Sleep(pollInterval)
	}
}

func saveStudyResults(t *testing.T, path string, model ModelEntry, cfg StudyConfig,
	results []StudyQuestionResult, totalTime time.Duration) {

	// Compute aggregates
	qaCorrect := 0
	var totalQALatency float64
	byType := make(map[string]*struct {
		correct int
		total   int
		latency float64
	})

	for _, r := range results {
		if r.QACorrect {
			qaCorrect++
		}
		totalQALatency += r.QALatencyMs

		bt, ok := byType[r.QuestionType]
		if !ok {
			bt = &struct {
				correct int
				total   int
				latency float64
			}{}
			byType[r.QuestionType] = bt
		}
		bt.total++
		if r.QACorrect {
			bt.correct++
		}
		bt.latency += r.QALatencyMs
	}

	btMap := make(map[string]StudyTypeResult, len(byType))
	for qtype, bt := range byType {
		btMap[qtype] = StudyTypeResult{
			Count:        bt.total,
			Accuracy:     float64(bt.correct) / float64(bt.total),
			AvgLatencyMs: bt.latency / float64(bt.total),
		}
	}

	output := StudyModelResult{
		ModelName:        model.Name,
		Provider:         model.Provider,
		ModelID:          model.Model,
		Corpus:           loadedCorpus,
		OverallAccuracy:  float64(qaCorrect) / float64(len(results)),
		AvgQALatencyMs:   totalQALatency / float64(len(results)),
		TotalTimeS:       totalTime.Seconds(),
		ByType:           btMap,
		Arm:              armMode(),
		BudgetMode:       budgetMode(),
		ScoreCombination: benchMemoryConfig().ScoreCombination,
		TemporalIndex:    benchMemoryConfig().EnableTemporalIndex,
		BudgetTable:      budgetTable(),
		QuestionFilter:   cfg.filter.info(),
		PromptSet:        activePromptInfo(),
		PerQuestion:      results,
	}

	// Not `data, _ :=`. When every question in a run failed, len(results) is
	// 0, the accuracy divisions are 0/0 = NaN, and json rejects NaN -- so the
	// discarded error produced a 0-BYTE result file, which then fails to
	// parse on the next run's resume. An unwritten file is the correct
	// outcome there: resume treats it as "nothing done yet" and retries.
	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		t.Logf("WARN: not saving %s: %v (no questions completed?)", path, err)
		return
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Logf("WARN: save %s: %v", path, err)
	}
}

// --- Comparison summary ---

func generateComparison(t *testing.T, cfg StudyConfig) {
	entries, err := os.ReadDir(cfg.OutputDir)
	if err != nil {
		t.Logf("WARN: cannot read output dir: %v", err)
		return
	}

	// Corpus rides along per entry, because a leaderboard is exactly where
	// mixing corpora does the most damage: the table sorts by accuracy, and a
	// model measured on oracle outranks a better model measured on _s purely
	// by having been handed the evidence. The digest makes that visible in the
	// file; the check below makes it visible on the terminal.
	type ComparisonEntry struct {
		ModelName       string                     `json:"model_name"`
		Provider        string                     `json:"provider"`
		ModelID         string                     `json:"model_id"`
		Corpus          corpusInfo                 `json:"corpus"`
		OverallAccuracy float64                    `json:"overall_accuracy"`
		AvgQALatencyMs  float64                    `json:"avg_qa_latency_ms"`
		TotalTimeS      float64                    `json:"total_time_s"`
		ByType          map[string]StudyTypeResult `json:"by_type"`
		QuestionFilter  *filterInfo                `json:"question_filter,omitempty"`
		Arm             string                     `json:"arm,omitempty"`
		PromptSet       promptInfo                 `json:"prompt_set"`
	}

	var comparison []ComparisonEntry

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "comparison.json" {
			continue
		}

		data, err := os.ReadFile(filepath.Join(cfg.OutputDir, entry.Name()))
		if err != nil {
			continue
		}

		var result StudyModelResult
		if err := json.Unmarshal(data, &result); err != nil {
			continue
		}

		comparison = append(comparison, ComparisonEntry{
			ModelName:       result.ModelName,
			Provider:        result.Provider,
			ModelID:         result.ModelID,
			Corpus:          result.Corpus,
			OverallAccuracy: result.OverallAccuracy,
			AvgQALatencyMs:  result.AvgQALatencyMs,
			TotalTimeS:      result.TotalTimeS,
			ByType:          result.ByType,
			QuestionFilter:  result.QuestionFilter,
			Arm:             result.Arm,
			PromptSet:       result.PromptSet,
		})
	}

	// One leaderboard, one corpus. A file written before results carried a
	// corpus has an empty digest, which counts as its own distinct group
	// rather than matching whatever it sits next to.
	// The filter digest joins the corpus digest in the key for the same
	// reason the corpus is there: a 30-question arm and a 500-question arm
	// are not comparable, and the table sorts by accuracy without saying so.
	corpora := make(map[string][]string)
	for _, c := range comparison {
		key := comparabilityKey(c.Corpus, c.QuestionFilter, c.Arm, c.PromptSet)
		corpora[key] = append(corpora[key], c.ModelName)
	}
	if len(corpora) > 1 {
		t.Errorf("%s mixes %d corpus/filter/arm/prompt groups — these accuracies are not comparable and the table below is meaningless:", cfg.OutputDir, len(corpora))
		for digest, models := range corpora {
			label := digest
			// Parts are appended corpus, filter, arm, prompts, so strip them in
			// reverse; otherwise a run with an arm but no filter leaves
			// "+arm:..." glued to the corpus digest.
			rest, promptPart, hasPrompts := strings.Cut(digest, " +prompts:")
			rest, armPart, hasArm := strings.Cut(rest, " +arm:")
			corpusDigest, filterPart, hasFilter := strings.Cut(rest, " +filter:")
			switch {
			case corpusDigest == "":
				label = "unrecorded (written before results carried a corpus)"
			default:
				if name := upstreamCorpora[corpusDigest]; name != "" {
					label = name + " " + corpusDigest[:12]
				} else {
					label = corpusDigest
				}
			}
			if hasArm {
				label += " [" + armPart + " arm]"
			}
			if hasFilter {
				label += " restricted to id list " + filterPart
			}
			if hasPrompts {
				label += " under prompt set " + promptPart
			}
			t.Errorf("  %s: %s", label, strings.Join(models, ", "))
		}
	}

	// Sort by accuracy descending
	sort.Slice(comparison, func(i, j int) bool {
		return comparison[i].OverallAccuracy > comparison[j].OverallAccuracy
	})

	compPath := filepath.Join(cfg.OutputDir, "comparison.json")
	data, _ := json.MarshalIndent(comparison, "", "  ")
	if err := os.WriteFile(compPath, data, 0644); err != nil {
		t.Logf("WARN: save comparison: %v", err)
		return
	}

	// Print leaderboard
	t.Logf("\n=== MODEL COMPARISON (sorted by accuracy) ===")
	t.Logf("%-25s %-12s %8s %12s %10s", "Model", "Provider", "Accuracy", "Avg QA ms", "Total s")
	t.Logf("%s", strings.Repeat("-", 75))
	for _, c := range comparison {
		t.Logf("%-25s %-12s %7.1f%% %12.0f %10.0f",
			c.ModelName, c.Provider, c.OverallAccuracy*100, c.AvgQALatencyMs, c.TotalTimeS)
	}
	t.Logf("\nComparison saved to %s", compPath)
}

// comparabilityKey groups results that may share a leaderboard: same corpus,
// same id list, same arm, same prompt text.
func comparabilityKey(corpus corpusInfo, filter *filterInfo, arm string, prompts promptInfo) string {
	key := corpus.Digest
	if filter != nil {
		key += " +filter:" + filter.Digest
	}
	if arm != "" && arm != "retrieval" {
		key += " +arm:" + arm
	}
	// And the prompt text: same corpus, ids and arm under a different
	// SHMEM_QA_PROMPT_FILE is a different experiment. Like the arm, the
	// default is left out of the key, so a file written before results
	// carried a prompt set groups with a run on the compiled defaults.
	if d := prompts.Digest; d != "" && d != compiledPromptDigest() {
		key += " +prompts:" + d
	}
	return key
}

// anthropicTemperature returns a temperature param wrapper safe for the
// given model. Opus 4.7 (and presumably future "extended thinking"
// models) reject explicit `temperature` with a 400 — the SDK's omit-when-
// missing semantics mean returning param.Opt[float64]{} (zero value)
// drops the field from the request body. For other models we send the
// caller-supplied value normally.
func anthropicTemperature(model string, value float64) param.Opt[float64] {
	if llm.SupportsTemperature(model) {
		return param.NewOpt(value)
	}
	return param.Opt[float64]{}
}

// The deny-list itself lives in internal/llm and is tested there. What this
// pins is that the batch path actually consults it — the failure that cost an
// Opus 5 batch was not a wrong list, it was a second list. A model on the
// deny-list must produce an omitted temperature field, which for the SDK
// means the zero-valued Opt.
func TestAnthropicTemperature_DelegatesToSharedDenyList(t *testing.T) {
	for _, model := range []string{"claude-opus-5", "claude-opus-4-8", "claude-sonnet-5", "claude-fable-5-1", "claude-haiku-5-5"} {
		if got := anthropicTemperature(model, 0.0); got.Valid() {
			t.Errorf("anthropicTemperature(%q) = set, want omitted — the batch "+
				"path would 400 on every request", model)
		}
	}
	for _, model := range []string{"claude-haiku-4-5-20251001", "claude-sonnet-4-6"} {
		if got := anthropicTemperature(model, 0.0); !got.Valid() {
			t.Errorf("anthropicTemperature(%q) = omitted, want set", model)
		}
	}
}

// TestCompletedOnly guards against the incremental-save race condition
// fixed 2026-07-22: a results[:done] prefix slice is unsafe because
// goroutines complete out of order, so a filled entry can sit past an
// unfilled gap left by a slower straggler at a lower index.
func TestCompletedOnly(t *testing.T) {
	results := make([]StudyQuestionResult, 5)
	results[0] = StudyQuestionResult{QuestionID: "q0", QACorrect: true}
	// results[1] left unfilled: simulates a straggler goroutine still in flight.
	results[2] = StudyQuestionResult{QuestionID: "q2", QACorrect: false}
	results[3] = StudyQuestionResult{QuestionID: "q3", QACorrect: true}
	// results[4] left unfilled.

	got := completedOnly(results)

	wantIDs := []string{"q0", "q2", "q3"}
	if len(got) != len(wantIDs) {
		t.Fatalf("completedOnly returned %d entries, want %d: %+v", len(got), len(wantIDs), got)
	}
	for i, want := range wantIDs {
		if got[i].QuestionID != want {
			t.Errorf("completedOnly()[%d].QuestionID = %q, want %q", i, got[i].QuestionID, want)
		}
	}
}

// lmeGoldRoute maps a LongMemEval question type to the shmem question type
// a correct classifier would give it (the gold-type and gold-prompt arms).
func lmeGoldRoute(questionType string) qa.QuestionType {
	switch questionType {
	case "multi-session":
		return qa.QuestionAggregative
	case "temporal-reasoning":
		return qa.QuestionTemporal
	case "knowledge-update":
		return qa.QuestionKnowledgeUpdate
	case "single-session-preference":
		return qa.QuestionPreference
	}
	return qa.QuestionDefault
}
