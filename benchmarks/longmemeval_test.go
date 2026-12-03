// Package benchmarks provides LongMemEval benchmark for shmem-go.
//
// Retrieval-only (MockLLM):
//
//	go test -v -timeout 600s ./benchmarks/ -run TestLongMemEvalRetrieval
//
// Full QA pipeline (requires ANTHROPIC_API_KEY):
//
//	go test -v -timeout 3600s ./benchmarks/ -run TestLongMemEvalQA
package benchmarks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// --- LongMemEval data structures ---

type longMemEvalItem struct {
	QuestionID         string          `json:"question_id"`
	QuestionType       string          `json:"question_type"`
	Question           string          `json:"question"`
	Answer             json.RawMessage `json:"answer"`
	QuestionDate       string          `json:"question_date"`
	HaystackSessions   [][]lmeTurn     `json:"haystack_sessions"`
	HaystackDates      []string        `json:"haystack_dates"`
	HaystackSessionIDs []string        `json:"haystack_session_ids"`
	AnswerSessionIDs   []string        `json:"answer_session_ids"`
}

func (item longMemEvalItem) answerString() string {
	var s string
	if err := json.Unmarshal(item.Answer, &s); err == nil {
		return s
	}
	var n float64
	if err := json.Unmarshal(item.Answer, &n); err == nil {
		return fmt.Sprintf("%g", n)
	}
	return string(item.Answer)
}

type lmeTurn struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	HasAnswer bool   `json:"has_answer"`
}

// --- Result types ---

type lmeResult struct {
	QuestionID          string
	QuestionType        string
	RetrievedSessionIDs []string
	AnswerSessionIDs    []string
	Recall              float64
	LatencyMs           float64
	BuildMs             float64
	NumFacts            int
	// Budget is the retrieval budget this question actually ran with, after
	// budgetForItem resolved any per-type table. Recorded because a flat run
	// and a per-type run are otherwise indistinguishable in the result file,
	// which is how the committed per-type numbers became unreproducible.
	Budget int
	// QA fields
	GeneratedAnswer string
	GroundTruth     string
	QACorrect       *bool // nil = not evaluated
	QALatencyMs     float64
	JudgeLatencyMs  float64
}

// --- LongMemEval date parser ---

func parseLMEDate(dateStr string) time.Time {
	// Format: "2023/04/10 (Mon) 17:50"
	parts := strings.Fields(dateStr)
	if len(parts) < 3 {
		return time.Now()
	}
	datePart := parts[0]
	timePart := parts[len(parts)-1]

	t, err := time.Parse("2006/01/02 15:04", datePart+" "+timePart)
	if err != nil {
		return time.Now()
	}
	return t
}

// --- Build and evaluate ---

// benchMemoryConfig is the MemoryDB config every benchmark store is built
// with. The env toggles let an arm be selected without editing the harness.
func benchMemoryConfig() db.MemoryConfig {
	config := db.DefaultMemoryConfig()
	config.FullScanThreshold = 10000
	// SHMEM_BENCH_FUSION selects the score-combination mode. Unset is the
	// default: rrf when the embedding index returns results, max otherwise.
	// "max" is no longer selectable here: it means the same as unset.
	if mode := os.Getenv("SHMEM_BENCH_FUSION"); mode != "" {
		config.ScoreCombination = mode
	}
	// SHMEM_BENCH_NO_TEMPORAL isolates the temporal index out of an arm. It
	// ranks by recency, which is close to orthogonal to relevance on this
	// dataset, so it has to be separable from the fusion question.
	if os.Getenv("SHMEM_BENCH_NO_TEMPORAL") == "1" {
		config.EnableTemporalIndex = false
	}
	return config
}

// scoreCombinationLabel renders a ScoreCombination for a log line, where ""
// would read as unset rather than as the library default.
func scoreCombinationLabel(mode string) string {
	if mode == "" {
		return `"" (default: rrf when the embedding index contributes, max otherwise)`
	}
	return mode
}

// buildDBForItem builds a question's store: one fact per haystack turn
// (allFactsForItem), each with the retrieval replay's stable id for its turn
// (assignTurnIDs), so every build of a store is identical and ranking ties
// break the same way on every run.
func buildDBForItem(t *testing.T, item longMemEvalItem, tmpDir string) (*db.MemoryDB, int, time.Duration) {
	config := benchMemoryConfig()

	memDB, err := db.NewMemoryDB(tmpDir, llm.NewMockLLM(), config)
	if err != nil {
		t.Fatalf("Create MemoryDB: %v", err)
	}

	buildStart := time.Now()
	facts := allFactsForItem(item)
	assignTurnIDs("lme", item.QuestionID, facts, lmeTurnKey)
	ids, err := memDB.InsertBatch(facts)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if len(ids) != len(facts) {
		t.Fatalf("Insert %s: %d of %d facts stored", item.QuestionID, len(ids), len(facts))
	}
	return memDB, len(facts), time.Since(buildStart)
}

// typeBudgets is the per-question-type retrieval budget, calibrated as the
// smallest k at which 95% of that type's questions have ALL their gold
// evidence inside the budget (measured over the full 500 on the long-haystack
// corpus; see benchmarks/results/retrieval_500/).
//
// A flat budget is wrong in both directions at once. single-session-user
// reaches full coverage at 8 facts, so 50 is six times what it needs, while
// multi-session needs 107 and at 50 is missing evidence on one question in
// seven before the reader ever sees it. Values carry a small margin over the
// measured requirement.
var typeBudgets = map[string]int{
	"single-session-user":       15,
	"knowledge-update":          25,
	"single-session-assistant":  30,
	"temporal-reasoning":        85,
	"single-session-preference": 100,
	"multi-session":             110,
}

// leanTypeBudgets trades evidence coverage for context size on purpose.
//
// typeBudgets maximises accuracy and costs ~5x fewer tokens than the whole
// transcript. The token multiple is the product claim, so the question this
// table answers is whether an ASYMMETRIC cut beats a flat one at equal cost:
// the four cheap types stay at their measured coverage floor, while the two
// expensive ones (temporal-reasoning and multi-session, 53% of the corpus
// between them) are cut well below theirs. If accuracy holds up better here
// than at a flat budget of comparable size, allocation is worth more than
// volume and the product should ship a per-shape table rather than one number.
var leanTypeBudgets = map[string]int{
	"single-session-user":       8,
	"knowledge-update":          19,
	"single-session-assistant":  26,
	"temporal-reasoning":        45,
	"single-session-preference": 40,
	"multi-session":             55,
}

// budgetForItem picks the retrieval budget. SHMEM_BENCH_TYPE_BUDGETS=1 selects
// the accuracy-calibrated per-type table and =lean the cost-calibrated one;
// otherwise the caller's flat budget stands.
//
// This keys off the benchmark's own question-type label rather than shmem's
// classifier on purpose: it isolates whether the BUDGET hypothesis holds from
// whether the classifier assigns the right shape, which are separate questions
// with separate fixes.
func budgetForItem(item longMemEvalItem, maxFacts int) int {
	var table map[string]int
	switch os.Getenv("SHMEM_BENCH_TYPE_BUDGETS") {
	case "1":
		table = typeBudgets
	case "lean":
		table = leanTypeBudgets
	default:
		return maxFacts
	}
	if b, ok := table[item.QuestionType]; ok {
		return b
	}
	return maxFacts
}

// budgetMode returns the raw SHMEM_BENCH_TYPE_BUDGETS value, and budgetTable
// the per-type table it selects (nil when the flat budget stands). Both are
// recorded in result files so a run's budget policy is readable rather than
// inferred.
func budgetMode() string { return os.Getenv("SHMEM_BENCH_TYPE_BUDGETS") }

func budgetTable() map[string]int {
	switch budgetMode() {
	case "1":
		return typeBudgets
	case "lean":
		return leanTypeBudgets
	}
	return nil
}

// describeBudget renders the active budget policy for the preflight log.
func describeBudget(maxFacts int) string {
	table := budgetTable()
	if table == nil {
		return fmt.Sprintf("flat %d", maxFacts)
	}
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, table[k]))
	}
	return fmt.Sprintf("per-type (%s): %s [flat %d for unlisted types]",
		budgetMode(), strings.Join(parts, ", "), maxFacts)
}

// sessionRecall is the fraction of the item's answer sessions that at least
// one of facts came from. Every arm that retrieves reports it this way, so
// per-question recall stays comparable across arms.
func sessionRecall(item longMemEvalItem, facts []types.Fact) float64 {
	r, _ := sessionRecallList(item, facts)
	return r
}

func sessionRecallList(item longMemEvalItem, facts []types.Fact) (float64, []string) {
	// Collect unique session IDs from retrieved facts
	retrievedSessions := make(map[string]bool)
	for _, fact := range facts {
		if sid, ok := fact.Metadata["session_id"]; ok && sid != "" {
			retrievedSessions[sid] = true
		}
	}

	retrievedList := make([]string, 0, len(retrievedSessions))
	for sid := range retrievedSessions {
		retrievedList = append(retrievedList, sid)
	}

	// Calculate recall: fraction of answer sessions retrieved
	answerSessions := make(map[string]bool)
	for _, sid := range item.AnswerSessionIDs {
		answerSessions[sid] = true
	}

	var recall float64
	if len(answerSessions) > 0 {
		hits := 0
		for sid := range answerSessions {
			if retrievedSessions[sid] {
				hits++
			}
		}
		recall = float64(hits) / float64(len(answerSessions))
	} else {
		if len(retrievedSessions) == 0 {
			recall = 1.0
		}
	}

	return recall, retrievedList
}

func evaluateRetrieval(memDB *db.MemoryDB, item longMemEvalItem, maxFacts int) (lmeResult, types.RecallResult) {
	// The budget decision lives here, not at the call sites. Every caller of
	// this function IS "the benchmark's retrieval", so all of them must honour
	// SHMEM_BENCH_TYPE_BUDGETS; routing it per-site is what let the study run
	// flat while its result files were labelled per-type, and a fourth call
	// site would have reintroduced that the moment one was added.
	budget := budgetForItem(item, maxFacts)

	// For small haystacks, retrieve ALL facts (matching Python behavior)
	storeLen, _ := memDB.Len()
	effectiveMax := budget
	if storeLen <= 200 && storeLen > effectiveMax {
		effectiveMax = storeLen
	}

	start := time.Now()
	recallResult, err := memDB.Recall(item.Question, effectiveMax, 0)
	latencyMs := float64(time.Since(start).Microseconds()) / 1000.0

	if err != nil {
		return lmeResult{
			QuestionID:       item.QuestionID,
			QuestionType:     item.QuestionType,
			AnswerSessionIDs: item.AnswerSessionIDs,
			LatencyMs:        latencyMs,
			Budget:           effectiveMax,
		}, recallResult
	}

	recall, retrievedList := sessionRecallList(item, recallResult.Facts)

	return lmeResult{
		QuestionID:          item.QuestionID,
		QuestionType:        item.QuestionType,
		RetrievedSessionIDs: retrievedList,
		AnswerSessionIDs:    item.AnswerSessionIDs,
		Recall:              recall,
		LatencyMs:           latencyMs,
		NumFacts:            len(recallResult.Facts),
		Budget:              effectiveMax,
	}, recallResult
}

// --- QA evaluation ---

// mapQuestionType maps LongMemEval question type to Go QA question type.
// This matches the Python benchmark's prompt selection logic.
func mapQuestionType(lmeType string) qa.QuestionType {
	switch lmeType {
	case "temporal-reasoning":
		return qa.QuestionTemporal
	case "multi-session":
		return qa.QuestionAggregative
	case "knowledge-update":
		return qa.QuestionKnowledgeUpdate
	case "single-session-preference":
		return qa.QuestionPreference
	default:
		// single-session-user, single-session-assistant
		return qa.QuestionDefault
	}
}

// answerQuestion generates an answer using the Go QA pipeline components.
// answerQuestion returns the model's answer, the QA call latency, and an
// error if the LLM call itself failed.
//
// The error is separate from the answer on purpose. This used to return the
// sentinel string "NOT FOUND" on a failed call, which is indistinguishable
// from a model that genuinely answered "NOT FOUND" — and callers persisted it
// as a normal result. During the 2026-09 refresh the OpenAI account ran out of
// credit mid-run and every subsequent call 429'd; the harness wrote 110
// "NOT FOUND" rows for gpt-5.6-sol and 30 for gpt-6-astra. Those rows do not
// merely lose accuracy, they move it in BOTH directions: on the abstention
// questions (question_id suffix _abs) the expected answer IS an abstention, so
// an outage scores CORRECT there and wrong everywhere else. And because resume
// skips any question already present in the results file, a poisoned row is
// permanent — re-running the model never revisits it.
//
// A failed call must therefore never reach the results file. Callers drop it
// and let resume retry the question on the next run. The exception is a model
// that used its whole output budget without answering: that is the model's
// answer, not an outage, so it is scored as an empty answer. Dropping it
// would shrink the denominator and raise the model's accuracy.
//
// runQA carries that contract; answerQuestion is its original three-value
// shape, kept so callers that do not record traces stay unchanged.
func answerQuestion(question string, facts []types.Fact, qaLLM llm.LLM,
	lmeType string, questionDate string) (string, float64, error) {

	out, err := runQA(question, facts, qaLLM, lmeType, questionDate)
	return out.Answer, out.LatencyMs, err
}

// qaOutcome is everything one QA call produced, including the inputs. The
// study paths only ever kept the extracted answer, so the prompt the model
// actually saw was unrecoverable afterwards -- which is the single most
// useful thing to look at when an answer is wrong.
type qaOutcome struct {
	Prompt    string
	Raw       string
	Answer    string
	LatencyMs float64
	// Note says why Answer is empty when the call did not fail, so a trace
	// can tell a model that answered nothing from one that was cut off.
	Note string
}

// buildQAPrompt assembles the prompt for one question. Extracted because the
// batch path re-implemented it inline, and two copies of a prompt builder is
// how two execution paths end up measuring different things.
func buildQAPrompt(question, lmeType, questionDate string, facts []types.Fact) (string, qa.QuestionType) {
	questionType := mapQuestionType(lmeType)

	// Format context (matching Python's format_facts_as_context)
	context := qa.FormatContext(facts, 0)

	// Use question date for temporal reasoning, not today's date
	dateForPrompt := questionDate
	if dateForPrompt == "" {
		dateForPrompt = time.Now().Format("2006/01/02")
	}

	// concise=true is the benchmark prompt; SHMEM_TEST_STUDY_CHAT_PROMPT=1
	// asks for the chat path's prompt instead (see chatPromptMode).
	return qa.BuildPrompt(question, context, questionType, dateForPrompt, !chatPromptMode()), questionType
}

// qaNoteBudgetExhausted marks an answer left empty because the model spent
// its whole output budget before answering.
const qaNoteBudgetExhausted = "output budget exhausted"

// runQA answers one question and reports what it took to do so.
func runQA(question string, facts []types.Fact, qaLLM llm.LLM,
	lmeType string, questionDate string) (qaOutcome, error) {

	prompt, questionType := buildQAPrompt(question, lmeType, questionDate, facts)

	start := time.Now()
	rawResponse, err := qaLLM.Generate(prompt)
	latencyMs := float64(time.Since(start).Microseconds()) / 1000.0

	out := qaOutcome{Prompt: prompt, Raw: rawResponse, LatencyMs: latencyMs}
	if errors.Is(err, llm.ErrOutputBudgetExhausted) {
		// Scored as an empty answer, not dropped: see answerQuestion.
		out.Note = qaNoteBudgetExhausted
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("QA call: %w", err)
	}

	out.Answer = qa.StripCitations(qa.ExtractAnswer(rawResponse, questionType))
	return out, nil
}

// buildJudgePrompt constructs the LLM judge prompt for evaluating answer correctness.
// Extracted so it can be reused by both synchronous and batch judge paths.
func buildJudgePrompt(question, generated, groundTruth, lmeType string) string {
	generated = strings.ReplaceAll(generated, `\`, "")
	groundTruth = strings.ReplaceAll(groundTruth, `\`, "")

	if lmeType == "single-session-preference" {
		return fmt.Sprintf(`You are evaluating whether a generated preference statement captures the same core preferences as the ground truth. Ground truths are natural-language rubrics describing a STYLE/THEME of preference, not an exact-match checklist.

Question: %s

Generated Answer: %s

Ground Truth: %s

Mark as CORRECT if:
- The core recommendation TYPE/theme matches (e.g., both mention the same product category, hobby, or activity)
- If the ground truth says preferences are "similar in style/theme to X, Y, Z", an answer citing DIFFERENT but thematically-equivalent examples (e.g. different nature documentaries, different guitar models in the same category) should be marked CORRECT — exact title/brand match is NOT required, only thematic fit
- Key personal details/experiences referenced in the ground truth are present OR the answer demonstrates equivalent personalization from the user's history
- Additional details or context beyond the ground truth are acceptable
- More specific items within the same category are acceptable

Mark as INCORRECT if:
- The generated answer misses the key personal details from the ground truth
- The core preference topic is different
- The answer contradicts the ground truth preferences
- The answer is generic without referencing user-specific context

Respond with JSON: {"correct": true or false, "explanation": "brief reason"}`, question, generated, groundTruth)
	}

	return fmt.Sprintf(`You are evaluating whether a generated answer is correct compared to the ground truth.

Question: %s

Generated Answer: %s

Ground Truth: %s

Evaluate if the generated answer contains the correct information from the ground truth.

Mark as CORRECT if:
- The key information/facts from the ground truth are present in the generated answer
- The answer includes the ground truth information plus additional details (supersets are fine)
- Numbers match (even with minor format differences like "$270" vs "270" vs "$270+")
- Equivalent phrasings, rephrasings, or different grammatical person (e.g. "my sister" and "her sister" referring to the same person are EQUIVALENT — don't penalize first-person vs third-person phrasing)
- The generated answer provides component figures that correctly sum/compute to the ground truth's total (e.g. "$416 + $440" is CORRECT for a ground truth of "$856", since 416+440=856) — do the arithmetic yourself before marking incorrect
- IMPORTANT: Both answers indicate the information is NOT available, NOT mentioned, or NOT in the context — even if phrased differently. For example, "You don't see Dr. Johnson, you see Dr. Smith" is equivalent to "Not enough information, you mentioned Dr. Smith not Dr. Johnson." Both convey the same thing: no info about the asked entity.
- The answer correctly identifies that the question asks about entity X but only entity Y is mentioned (same conclusion as ground truth), even when phrased as directly answering with entity Y — but ONLY when the answer explicitly states that the other entity/event isn't mentioned or hasn't occurred (e.g. "X happened first; Y was never mentioned as completed" is equivalent to "not enough info, Y not mentioned"). An answer that simply picks between the options without saying anything is missing does NOT qualify — judge it by the selection rule below.

SELECTION QUESTIONS — read this before judging any question that offers a choice:
If the question asks which of several named options applies ("which did I do first, X or Y?", "which did I buy, A or B?"), the answer is CORRECT only if it SELECTS the ground truth option as its answer. Naming the other option as the answer is INCORRECT even when the ground truth option also appears in the sentence — which it usually does, because these answers are phrased as comparisons.

For example, if the ground truth is "the red one" then "The blue one — you got it before the red one" is INCORRECT. The words "the red one" are present, but they are not the answer; they are the thing being compared against. Ask yourself what the answer SELECTS, not what it MENTIONS.

Mark as INCORRECT if:
- The core facts/numbers are wrong (e.g., different count, wrong name, wrong date) with no reconciling arithmetic
- The answer is "I don't know" when the ground truth has a specific answer
- The answer contradicts the ground truth
- The answer selects a different option than the ground truth on a selection question (see above), regardless of what else it mentions
- One answer says info IS available while the other says it is NOT
- The answer confidently asserts unstated information as fact (e.g. assumes an unmentioned duration/value) while the ground truth says that information was never provided

Respond with JSON: {"correct": true or false, "explanation": "brief reason"}`, question, generated, groundTruth)
}

// quickJudgeMatch short-circuits the LLM judge when the answer is literally the
// ground truth. Returns (matched, explanation); on a miss the caller falls
// through to the judge, which is the only thing here that can read meaning.
//
// It deliberately does NOT accept the ground truth appearing somewhere inside a
// longer answer. That containment rule used to live here, and it credited any
// answer that merely mentioned the right string:
//
//	ground truth "the red one"
//	answer       "The blue one — you got it before the red one"   -> credited
//
// On questions that offer a choice, the correct option is almost always named
// in the answer, because the answer is phrased as a comparison. So a model
// picking at random scored about half of them, and a model with no memory at
// all scored 55% on that shape against 19% on everything else. Short ground
// truths made it worse still: "4" is a substring of "about 14 days".
//
// Letting those fall through costs a judge call each. That is the right trade:
// the judge prompt has an explicit rule for selection questions, and a wrong
// verdict is more expensive than a Haiku call.
func quickJudgeMatch(generated, groundTruth string) (bool, string) {
	generated = strings.ReplaceAll(generated, `\`, "")
	groundTruth = strings.ReplaceAll(groundTruth, `\`, "")

	nonAlphaNum := regexp.MustCompile(`[^a-z0-9 ]`)
	genClean := nonAlphaNum.ReplaceAllString(strings.ToLower(generated), "")
	gtClean := nonAlphaNum.ReplaceAllString(strings.ToLower(groundTruth), "")
	if genClean != "" && gtClean != "" && genClean == gtClean {
		return true, "exact match after normalization"
	}
	return false, ""
}

// parseJudgeResponse parses a judge LLM response into a correctness verdict.
func parseJudgeResponse(response, generated, groundTruth string) (bool, string) {
	jsonRe := regexp.MustCompile(`\{[^}]+\}`)
	jsonMatch := jsonRe.FindString(response)
	if jsonMatch != "" {
		var data struct {
			Correct     bool   `json:"correct"`
			Explanation string `json:"explanation"`
		}
		if err := json.Unmarshal([]byte(jsonMatch), &data); err == nil {
			return data.Correct, data.Explanation
		}
	}

	lower := strings.ToLower(response)
	if strings.Contains(lower, `"correct": true`) || strings.Contains(lower, `"correct":true`) || strings.Contains(lower, "is correct") {
		return true, response[:min(100, len(response))]
	}
	return false, response[:min(100, len(response))]
}

// judgeOutcome records how a verdict was reached, not just what it was.
//
// Source matters as much as Correct: a question resolved by quickJudgeMatch
// never reached the judge, so attributing its verdict to the judge model
// would misdescribe the run. The rationale was being computed and discarded
// by all three study paths.
type judgeOutcome struct {
	Correct   bool
	Prompt    string // empty when quick-matched: no judge call was made
	Raw       string
	Rationale string
	Source    string // "quick_match" | "llm" | "string_fallback"
	LatencyMs float64
}

// runJudge evaluates one answer and reports how it decided.
func runJudge(question, generated, groundTruth string, judgeLLM llm.LLM,
	lmeType string) judgeOutcome {

	if matched, explanation := quickJudgeMatch(generated, groundTruth); matched {
		return judgeOutcome{
			Correct:   true,
			Rationale: explanation,
			Source:    "quick_match",
		}
	}

	prompt := buildJudgePrompt(question, generated, groundTruth, lmeType)

	start := time.Now()
	response, err := judgeLLM.Generate(prompt)
	latencyMs := float64(time.Since(start).Microseconds()) / 1000.0

	if err != nil {
		// Fallback to string matching. Callers must count these with
		// isJudgeFallback and fail the run: string matching cannot score
		// rubric-style ground truths, so a run full of fallbacks reports a
		// plausible-looking accuracy that is far too low.
		return judgeOutcome{
			Correct:   evaluateAnswerStringMatch(generated, groundTruth),
			Prompt:    prompt,
			Rationale: judgeFallbackPrefix + " " + err.Error(),
			Source:    "string_fallback",
			LatencyMs: latencyMs,
		}
	}

	correct, explanation := parseJudgeResponse(response, generated, groundTruth)
	return judgeOutcome{
		Correct:   correct,
		Prompt:    prompt,
		Raw:       response,
		Rationale: explanation,
		Source:    "llm",
		LatencyMs: latencyMs,
	}
}

// llmJudgeAnswer is the original three-value shape, kept so locomo_test.go and
// other non-tracing callers stay unchanged.
func llmJudgeAnswer(question, generated, groundTruth string, judgeLLM llm.LLM,
	lmeType string) (bool, string, float64) {

	out := runJudge(question, generated, groundTruth, judgeLLM, lmeType)
	return out.Correct, out.Rationale, out.LatencyMs
}

const judgeFallbackPrefix = "fallback:"

// isJudgeFallback reports whether an llmJudgeAnswer explanation means the
// judge call failed and the verdict came from string matching instead.
func isJudgeFallback(explanation string) bool {
	return strings.HasPrefix(explanation, judgeFallbackPrefix)
}

// failOnJudgeFallbacks fails the test when n verdicts came from string
// matching after a failed judge call. Those verdicts are not comparable to
// judged ones, so the accuracy the run reports is not valid.
func failOnJudgeFallbacks(t testing.TB, label string, n int) {
	t.Helper()
	if n > 0 {
		t.Errorf("%s: %d answers were scored by string match after a failed judge call; the reported accuracy is not valid. Re-score them with TestRejudgeExisting, or rerun.", label, n)
	}
}

// preflightJudge makes one judge call before a run spends anything on QA,
// so a missing key, a bad key or an unavailable judge model stops the run
// up front instead of degrading every verdict to string matching.
func preflightJudge(t testing.TB, judgeLLM llm.LLM) {
	t.Helper()
	if _, err := judgeLLM.Generate(`Reply with {"correct": true}.`); err != nil {
		t.Fatalf("judge LLM is not usable (check its API key, e.g. ANTHROPIC_API_KEY for the default Anthropic judge): %v", err)
	}
}

// evaluateAnswerStringMatch is a simple string-matching fallback.
func evaluateAnswerStringMatch(generated, groundTruth string) bool {
	genLower := strings.ToLower(strings.TrimSpace(generated))
	truthLower := strings.ToLower(strings.TrimSpace(groundTruth))

	if genLower == truthLower {
		return true
	}
	if strings.Contains(genLower, truthLower) {
		return true
	}
	if len(genLower) > 3 && strings.Contains(truthLower, genLower) {
		return true
	}
	return false
}

// --- Dataset loader ---

// corpusInfo identifies the exact corpus a run was measured against.
//
// LongMemEval ships two corpora that differ by a factor of ~75 in haystack
// size, and a score means nothing without knowing which one produced it:
// oracle holds only the evidence sessions, while _s buries that evidence in
// ~48 sessions of distractors. Scores differ by tens of points between them.
//
// Recording a path is not enough, because a path says nothing about what the
// bytes are. A local copy of _s used here through 2026-10 turned out to have
// had 15 non-empty distractor sessions removed from 14 questions by a step
// nobody kept — discovered only by diffing it against upstream. So the digest
// goes in every result file, and a result whose Digest does not match the
// published upstream value is a result measured against something else.
type corpusInfo struct {
	// Name is the corpus file's base name, never the path it was read from.
	// Result files under benchmarks/results/ are committed and public, and
	// LONGMEMEVAL_PATH is routinely absolute — run_study_refresh.sh builds it
	// with $(pwd) — so recording the resolved path would publish the
	// operator's home directory. The digest below identifies the bytes far
	// more precisely than a path would anyway.
	Name      string `json:"name"`
	Digest    string `json:"sha256"`
	Bytes     int64  `json:"bytes"`
	Questions int    `json:"questions"`
	Sessions  int    `json:"sessions"` // total across all questions
	Turns     int    `json:"turns"`    // total across all sessions
	Upstream  string `json:"upstream"` // which published corpus this matches, or ""
	// Superseded names a real upstream release that has since been replaced.
	// Set only when Upstream is empty.
	Superseded string `json:"superseded,omitempty"`
}

// Published upstream digests. The current release is `longmemeval-cleaned`
// (2025-09-19), which is what the authors' own README tells you to download
// and what scripts/fetch-datasets.sh verifies against:
//
//	[2025/09] We have further cleaned up the history sessions to prevent
//	          interference on answer correctness.
//
// The 2024-10 repo is superseded, and silently measuring against it is the
// specific mistake worth catching: its _s differs from _s_cleaned by 623 empty
// sessions (inert) plus 15 distractor sessions the authors removed for
// interfering with answer correctness. Measured on shmem, those 15 cost three
// questions of the fourteen they touch — 0.6 points on the full corpus — all
// in the direction of the retired corpus scoring WORSE. So a run against it
// does not look broken, it just looks slightly weaker, which is exactly the
// kind of difference nobody chases down.
//
// The oracle file is byte-identical in both repos.
var upstreamCorpora = map[string]string{
	"821a2034d219ab45846873dd14c14f12cfe7776e73527a483f9dac095d38620c": "longmemeval_oracle",
	"d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442": "longmemeval_s_cleaned",
}

// supersededCorpora are real upstream releases that have since been replaced.
// Naming them is better than calling them unrecognized: "this is the 2024
// corpus, the authors replaced it" is actionable, "unknown corpus" is not.
var supersededCorpora = map[string]string{
	"08d8dad4be43ee2049a22ff5674eb86725d0ce5ff434cde2627e5e8e7e117894": "longmemeval_s (2024-10 release, superseded by longmemeval_s_cleaned)",
}

// loadedCorpus describes the corpus the current run loaded. Result writers
// embed it so a result file is self-identifying.
var loadedCorpus corpusInfo

// corpusCandidates is where the harness looks when LONGMEMEVAL_PATH is unset,
// in order. The long-haystack corpus comes first because it is what every
// published shmem retrieval number uses, so a machine holding both does not
// quietly measure the easy one. _s_cleaned is the authors' current release;
// the bare _s name is the retired 2024 one, listed only so an old checkout
// still finds something and is told what it found.
//
// TestFetchedFilenamesAreWhatTheLoaderLooksFor keeps these in step with the
// names scripts/fetch-datasets.sh writes.
var corpusCandidates = []string{
	"../data/longmemeval/longmemeval_s_cleaned.json",
	"../data/longmemeval/longmemeval_s.json",
	"../data/longmemeval/longmemeval_oracle.json",
}

// defaultCorpusCandidates renders the candidate list for assertions.
func defaultCorpusCandidates() string { return strings.Join(corpusCandidates, "\n") }

func loadLongMemEval(t *testing.T) []longMemEvalItem {
	dataPath := os.Getenv("LONGMEMEVAL_PATH")
	if dataPath == "" {
		for _, p := range corpusCandidates {
			if _, err := os.Stat(p); err == nil {
				dataPath = p
				break
			}
		}
	}
	if dataPath == "" {
		t.Skip("LongMemEval dataset not found. Run scripts/fetch-datasets.sh, or set LONGMEMEVAL_PATH.")
	}

	// Timed from read through digest: this is paid once per test binary, so
	// it is the floor under every smoke run and worth seeing when it moves.
	loadStart := time.Now()
	data, err := os.ReadFile(dataPath)
	if err != nil {
		t.Fatalf("Read dataset: %v", err)
	}

	var items []longMemEvalItem
	if err := json.Unmarshal(data, &items); err != nil {
		t.Fatalf("Parse dataset: %v", err)
	}

	loadedCorpus = describeCorpus(dataPath, data, items)
	loadTime := time.Since(loadStart)

	typeCounts := make(map[string]int)
	for _, item := range items {
		typeCounts[item.QuestionType]++
	}
	// The resolved path is logged (logs are local) but never recorded.
	t.Logf("Corpus: %s  [%s]  loaded in %s", loadedCorpus.Name, dataPath, loadTime.Round(time.Millisecond))
	t.Logf("  sha256     %s", loadedCorpus.Digest)
	switch {
	case loadedCorpus.Upstream != "":
		t.Logf("  matches    upstream %s", loadedCorpus.Upstream)
	case loadedCorpus.Superseded != "":
		t.Logf("  matches    %s", loadedCorpus.Superseded)
		t.Logf("  WARNING    this corpus was RETIRED by its authors. Numbers from it are")
		t.Logf("             not comparable to published shmem results. Run")
		t.Logf("             scripts/fetch-datasets.sh to get the current release.")
	default:
		t.Logf("  matches    NO published upstream corpus — results are not comparable to anyone else's")
	}
	t.Logf("  questions  %d", loadedCorpus.Questions)
	t.Logf("  haystack   %d sessions, %d turns (%.1f sessions, %.0f turns per question)",
		loadedCorpus.Sessions, loadedCorpus.Turns,
		float64(loadedCorpus.Sessions)/float64(loadedCorpus.Questions),
		float64(loadedCorpus.Turns)/float64(loadedCorpus.Questions))
	for qtype, count := range typeCounts {
		t.Logf("  %s: %d", qtype, count)
	}

	return items
}

func describeCorpus(path string, raw []byte, items []longMemEvalItem) corpusInfo {
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	info := corpusInfo{
		Name:      filepath.Base(path),
		Digest:    digest,
		Bytes:     int64(len(raw)),
		Questions: len(items),
		Upstream:  upstreamCorpora[digest],
	}
	if info.Upstream == "" {
		info.Superseded = supersededCorpora[digest]
	}
	for _, item := range items {
		info.Sessions += len(item.HaystackSessions)
		for _, session := range item.HaystackSessions {
			info.Turns += len(session)
		}
	}
	return info
}

// --- Test: Retrieval only (no LLM needed) ---

func TestLongMemEvalRetrieval(t *testing.T) {
	// Preferring _s turns this from a few seconds into a minute or two, since
	// it builds a ~490-turn store per question. That is the right default for
	// a benchmark but not for someone running `go test ./...` with the corpora
	// on disk, so -short opts out.
	if testing.Short() {
		t.Skip("skipping the full-haystack retrieval run under -short")
	}
	items := loadLongMemEval(t)

	maxFacts := 50
	resultsByType := make(map[string][]lmeResult)
	var totalFacts int
	totalStart := time.Now()

	for i, item := range items {
		tmpDir := t.TempDir()
		memDB, nFacts, buildDur := buildDBForItem(t, item, tmpDir)
		totalFacts += nFacts

		result, _ := evaluateRetrieval(memDB, item, maxFacts)
		result.BuildMs = float64(buildDur.Microseconds()) / 1000.0

		resultsByType[item.QuestionType] = append(resultsByType[item.QuestionType], result)
		memDB.Close()

		if (i+1)%50 == 0 {
			elapsed := time.Since(totalStart)
			var totalRecall float64
			var count int
			for _, results := range resultsByType {
				for _, r := range results {
					totalRecall += r.Recall
					count++
				}
			}
			t.Logf("  [%d/%d] %.1fs elapsed, recall: %.1f%%",
				i+1, len(items), elapsed.Seconds(), totalRecall/float64(count)*100)
		}
	}

	totalTime := time.Since(totalStart)
	printRetrievalResults(t, items, resultsByType, totalFacts, totalTime)
}

// --- Test: Full QA pipeline (requires ANTHROPIC_API_KEY) ---

func TestLongMemEvalQA(t *testing.T) {
	if os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("ANTHROPIC_API_KEY not set. Required for QA benchmark.")
	}

	items := loadLongMemEval(t)

	// Get QA model from env or default to Opus
	qaModel := os.Getenv("LONGMEMEVAL_QA_MODEL")
	if qaModel == "" {
		qaModel = "claude-opus-4-6"
	}
	t.Logf("QA model: %s", qaModel)

	qaLLM, err := llm.NewAnthropicLLM(qaModel, 2048)
	if err != nil {
		t.Fatalf("Create QA LLM: %v", err)
	}

	// Judge uses default routing LLM (Haiku for cost efficiency)
	judgeLLM, err := llm.NewAnthropicLLM("claude-haiku-4-5-20251001", 512)
	if err != nil {
		t.Fatalf("Create judge LLM: %v", err)
	}
	preflightJudge(t, judgeLLM)
	judgeFallbacks := 0

	maxFacts := 50
	resultsByType := make(map[string][]lmeResult)
	var totalFacts int
	totalStart := time.Now()

	for i, item := range items {
		tmpDir := t.TempDir()
		memDB, nFacts, buildDur := buildDBForItem(t, item, tmpDir)
		totalFacts += nFacts

		// Retrieval
		result, recallResult := evaluateRetrieval(memDB, item, maxFacts)
		result.BuildMs = float64(buildDur.Microseconds()) / 1000.0
		memDB.Close()

		groundTruth := item.answerString()
		result.GroundTruth = groundTruth

		// QA: generate answer
		generated, qaLatency, qaErr := answerQuestion(
			item.Question, recallResult.Facts, qaLLM,
			item.QuestionType, item.QuestionDate,
		)
		if qaErr != nil {
			// Drop the question rather than score a failed call. See
			// answerQuestion's doc comment.
			fmt.Fprintf(os.Stderr, "    q%d dropped: %v\n", i, qaErr)
			continue
		}
		result.GeneratedAnswer = generated
		result.QALatencyMs = qaLatency

		// Judge
		correct, explanation, judgeLatency := llmJudgeAnswer(
			item.Question, generated, groundTruth, judgeLLM, item.QuestionType,
		)
		if isJudgeFallback(explanation) {
			judgeFallbacks++
			fmt.Fprintf(os.Stderr, "    q%d judge failed, scored by string match: %s\n", i, explanation)
		}
		result.QACorrect = &correct
		result.JudgeLatencyMs = judgeLatency

		resultsByType[item.QuestionType] = append(resultsByType[item.QuestionType], result)

		if (i+1)%10 == 0 {
			elapsed := time.Since(totalStart)
			var totalRecall float64
			qaCorrect := 0
			count := 0
			for _, results := range resultsByType {
				for _, r := range results {
					totalRecall += r.Recall
					if r.QACorrect != nil && *r.QACorrect {
						qaCorrect++
					}
					count++
				}
			}
			// Use fmt to stderr for real-time progress (t.Logf is buffered until test end)
			fmt.Fprintf(os.Stderr, "  [%d/%d] %.1fs, recall=%.1f%%, QA=%d/%d (%.1f%%)\n",
				i+1, len(items), elapsed.Seconds(),
				totalRecall/float64(count)*100,
				qaCorrect, count, float64(qaCorrect)/float64(count)*100)
		}
	}

	totalTime := time.Since(totalStart)

	// Print retrieval results
	printRetrievalResults(t, items, resultsByType, totalFacts, totalTime)

	// Print QA results
	t.Logf("\n=== QA ACCURACY ===")
	t.Logf("QA model: %s", qaModel)

	overallCorrect := 0
	overallTotal := 0

	qtypes := make([]string, 0, len(resultsByType))
	for qt := range resultsByType {
		qtypes = append(qtypes, qt)
	}
	sort.Strings(qtypes)

	for _, qtype := range qtypes {
		results := resultsByType[qtype]
		correct := 0
		var qaLatency, judgeLatency float64
		for _, r := range results {
			if r.QACorrect != nil && *r.QACorrect {
				correct++
			}
			qaLatency += r.QALatencyMs
			judgeLatency += r.JudgeLatencyMs
		}
		n := len(results)
		t.Logf("  %-30s: QA=%.1f%% (%d/%d) avg_qa=%.0fms avg_judge=%.0fms",
			qtype, float64(correct)/float64(n)*100, correct, n,
			qaLatency/float64(n), judgeLatency/float64(n))
		overallCorrect += correct
		overallTotal += n
	}

	t.Logf("\n  Overall QA accuracy: %.1f%% (%d/%d)",
		float64(overallCorrect)/float64(overallTotal)*100, overallCorrect, overallTotal)
	t.Logf("  Total time: %.1fs", totalTime.Seconds())

	// Save results to JSON
	outputPath := os.Getenv("LONGMEMEVAL_OUTPUT")
	if outputPath != "" {
		saveQAResults(t, outputPath, qaModel, resultsByType, totalFacts, totalTime)
	}
	failOnJudgeFallbacks(t, qaModel, judgeFallbacks)
}

func saveQAResults(t *testing.T, path, qaModel string, resultsByType map[string][]lmeResult, totalFacts int, totalTime time.Duration) {
	byType := make(map[string]interface{})
	var perQuestion []interface{}

	for qtype, results := range resultsByType {
		correct := 0
		for _, r := range results {
			if r.QACorrect != nil && *r.QACorrect {
				correct++
			}
			qaC := false
			if r.QACorrect != nil {
				qaC = *r.QACorrect
			}
			perQuestion = append(perQuestion, map[string]interface{}{
				"question_id":      r.QuestionID,
				"question_type":    r.QuestionType,
				"ground_truth":     r.GroundTruth,
				"generated_answer": r.GeneratedAnswer,
				"qa_correct":       qaC,
				"recall":           r.Recall,
			})
		}
		byType[qtype] = map[string]interface{}{
			"count":       len(results),
			"qa_accuracy": float64(correct) / float64(len(results)),
		}
	}

	output := map[string]interface{}{
		"benchmark":    "LongMemEval",
		"corpus":       loadedCorpus,
		"prompt_set":   activePromptInfo(),
		"qa_model":     qaModel,
		"max_facts":    50,
		"total_facts":  totalFacts,
		"total_time_s": totalTime.Seconds(),
		"by_type":      byType,
		"per_question": perQuestion,
	}

	data, _ := json.MarshalIndent(output, "", "  ")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Logf("WARN: failed to save results: %v", err)
	} else {
		t.Logf("Results saved to %s", path)
	}
}

// --- Shared reporting ---

func printRetrievalResults(t *testing.T, items []longMemEvalItem, resultsByType map[string][]lmeResult, totalFacts int, totalTime time.Duration) {
	t.Logf("\n=== LONGMEMEVAL RETRIEVAL RESULTS ===")
	t.Logf("Total questions: %d", len(items))
	t.Logf("Total facts processed: %d", totalFacts)

	var overallRecall, overallLatency, overallBuild float64
	var overallCount int

	qtypes := make([]string, 0, len(resultsByType))
	for qt := range resultsByType {
		qtypes = append(qtypes, qt)
	}
	sort.Strings(qtypes)

	t.Logf("\n--- Per-type ---")
	for _, qtype := range qtypes {
		results := resultsByType[qtype]
		var sumRecall, sumLatency, sumBuild float64
		perfectRecall := 0
		for _, r := range results {
			sumRecall += r.Recall
			sumLatency += r.LatencyMs
			sumBuild += r.BuildMs
			if r.Recall == 1.0 {
				perfectRecall++
			}
		}
		n := len(results)
		t.Logf("  %-30s: recall=%.1f%% perfect=%.1f%% n=%d avg_latency=%.1fms avg_build=%.1fms",
			qtype, sumRecall/float64(n)*100, float64(perfectRecall)/float64(n)*100,
			n, sumLatency/float64(n), sumBuild/float64(n))

		overallRecall += sumRecall
		overallLatency += sumLatency
		overallBuild += sumBuild
		overallCount += n
	}

	t.Logf("\n--- Overall ---")
	t.Logf("Recall:       %.1f%%", overallRecall/float64(overallCount)*100)
	t.Logf("Avg latency:  %.1fms", overallLatency/float64(overallCount))
	t.Logf("Avg build:    %.1fms", overallBuild/float64(overallCount))
	t.Logf("Total time:   %.1fs", totalTime.Seconds())
}
