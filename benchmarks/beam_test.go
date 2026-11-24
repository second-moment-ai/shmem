package benchmarks

// BEAM ("Beyond a Million Tokens", Tavakoli et al., ICLR 2026) run in-process
// against shmem's production ask path.
//
// What one run measures: for every conversation in one size bucket, every
// chat turn is inserted into a fresh store (one store per conversation), then
// each of the conversation's 20 probing questions is answered on ONE arm:
//
//	ask   qa.Pipeline.Ask over that store — the production path, with every
//	      current feature on (classifier, time filter, per-type budget).
//	none  the same shmem prompt with an empty context — what the QA model
//	      answers from the question alone, and the "without shmem" baseline.
//
// Each answer is scored against the question's rubric, a list of nuggets,
// one judge call per nugget on BEAM's 0 / 0.5 / 1 scale, averaged per
// question. Event-ordering questions additionally get Kendall tau-b between
// the order of events the answer names and the rubric's order, after an LLM
// alignment step, which is how BEAM itself scores that ability.
//
// Dataset: the HuggingFace parquet (Mohammadta/BEAM, CC BY-SA 4.0) exported
// to one JSONL file per bucket by scripts/export-beam.py, one line per
// conversation with its batches of turns and its questions. BEAM_PATH names
// the directory; the test skips without it.
//
// Timestamps. BEAM dates a conversation per BATCH, not per turn: the first
// turn of each batch carries a time_anchor ("March-15-2024") and the rest
// carry none. Every turn here gets its batch's anchor, stepped by one second
// per turn in transcript order, so a chronological sort reproduces the
// transcript without inventing dates. A batch is also a session
// (session_id), since that is what a batch is in BEAM's generation.
//
// Every store is tagged project=beam (metadata and membership), so the
// provenance preamble reads the same on every arm and the tag is an exact
// selector if anything ever leaks. Results carry the dataset file digests.
//
// Usage:
//
//	BEAM_PATH=~/repos/shmem-worktrees/data/beam BEAM_BUCKET=100K BEAM_ARM=ask \
//	  BEAM_OUTPUT=/tmp/beam-out go test -tags sqlite_fts5 -run TestBEAM -v -timeout 0 ./benchmarks/
//
// Knobs (all environment): BEAM_BUCKET (100K|500K|1M, default 100K),
// BEAM_ARM (ask|none, default ask), BEAM_QA_PROVIDER / BEAM_QA_MODEL
// (default anthropic / claude-haiku-5-5), BEAM_JUDGE_PROVIDER /
// BEAM_JUDGE_MODEL (default anthropic / claude-sonnet-5), BEAM_LIMIT (first
// N conversations), BEAM_QUESTIONS (first N questions per conversation,
// smoke only), BEAM_CONCURRENCY (conversations in flight, default 4),
// BEAM_OUTPUT (required: a directory; per-conversation files make the run
// resumable), BEAM_STORE_CACHE (keep built stores between arms),
// BEAM_PROJECT (default beam).

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

// --- Dataset ---

// beamStoreFacts is a conversation's facts as every arm stores them:
// beamFacts with the retrieval replay's stable turn-keyed fact ids. It
// returns the facts and how many turns used the fallback date.
func beamStoreFacts(conv beamConversation, project string) ([]types.Fact, int) {
	facts, _, fallbackTurns := beamFacts(conv, project)
	assignTurnIDs("beam", conv.ConversationID, facts, beamTurnKey)
	return facts, fallbackTurns
}

// The conversation types, beamFacts and beamLastAnchor live in
// beam_data_test.go, shared with the retrieval replay.

type beamCorpus struct {
	Path   string `json:"path"`
	Digest string `json:"sha256"`
	Bucket string `json:"bucket"`
}

func loadBEAM(t *testing.T, path, bucket string) ([]beamConversation, beamCorpus) {
	file := filepath.Join(path, bucket+".jsonl")
	f, err := os.Open(file)
	if err != nil {
		t.Skipf("BEAM bucket %s not found at %s (run scripts/export-beam.py; set BEAM_PATH)", bucket, file)
	}
	defer f.Close()

	h := sha256.New()
	reader := bufio.NewReaderSize(io.TeeReader(f, h), 1<<20)
	var convs []beamConversation
	dec := json.NewDecoder(reader)
	for {
		var c beamConversation
		if err := dec.Decode(&c); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		if c.Bucket == "" {
			c.Bucket = bucket
		}
		convs = append(convs, c)
	}
	return convs, beamCorpus{Path: file, Digest: hex.EncodeToString(h.Sum(nil)), Bucket: bucket}
}

// --- Results ---

type beamNuggetVerdict struct {
	Nugget string   `json:"nugget"`
	Score  *float64 `json:"score"` // nil = the judge never produced a verdict; dropped from the mean
	Reason string   `json:"reason"`
}

// beamQuestionResult is one question on one arm: the per-question record
// every benchmark in the unified harness is meant to emit.
type beamQuestionResult struct {
	Benchmark      string `json:"benchmark"`
	Bucket         string `json:"bucket"`
	ConversationID string `json:"conversation_id"`
	QuestionID     string `json:"question_id"`
	Ability        string `json:"ability"`
	Question       string `json:"question"`
	Arm            string `json:"arm"`
	HaystackFacts  int    `json:"haystack_facts"`
	HaystackChars  int    `json:"haystack_chars"`

	Answer         string  `json:"answer"`
	RawResponse    string  `json:"raw_response"`
	PromptChars    int     `json:"prompt_chars"`
	FactsConsulted int     `json:"facts_consulted"`
	Budget         int     `json:"budget"`
	ClassifiedType string  `json:"classified_type,omitempty"`
	Classifier     string  `json:"classifier,omitempty"`
	TimeFiltered   bool    `json:"time_filtered"`
	RetrievalMs    float64 `json:"retrieval_ms"`
	QALatencyMs    float64 `json:"qa_latency_ms"`
	QANote         string  `json:"qa_note,omitempty"`
	// full arm only.
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	// ask arm only: the retrieval replay's id for the question
	// ("<conversation_id>-q<index>"), the retrieval arm, the facts in the
	// prompt, and the facts the context budget left out.
	ReplayID     string   `json:"replay_id,omitempty"`
	RetrievalArm string   `json:"retrieval_arm,omitempty"`
	FactIDs      []string `json:"fact_ids,omitempty"`
	FactsDropped int      `json:"facts_dropped,omitempty"`

	Nuggets        []beamNuggetVerdict `json:"nuggets"`
	Score          *float64            `json:"score"` // mean of scored nuggets; nil when none scored
	Unscored       int                 `json:"unscored"`
	ScoreMethod    string              `json:"score_method"`
	TauB           *float64            `json:"tau_b,omitempty"` // event_ordering only
	TauMatched     int                 `json:"tau_matched,omitempty"`
	TauExtracted   int                 `json:"tau_extracted,omitempty"`
	JudgeLatencyMs float64             `json:"judge_latency_ms"`
}

type beamConversationResult struct {
	ConversationID string  `json:"conversation_id"`
	Bucket         string  `json:"bucket"`
	Arm            string  `json:"arm"`
	Facts          int     `json:"facts"`
	Chars          int     `json:"chars"`
	FallbackTurns  int     `json:"fallback_date_turns"`
	Now            string  `json:"now"`
	IngestMs       float64 `json:"ingest_ms"`
	// full arm only: count_tokens of the history block plus one prompt,
	// and whether that fit fullContextWindow. An over-window
	// conversation has every question unscored with qaNoteExceedsWindow.
	HistoryTokens int                  `json:"history_tokens,omitempty"`
	ExceedsWindow bool                 `json:"exceeds_window,omitempty"`
	Questions     []beamQuestionResult `json:"questions"`
}

type beamRunSettings struct {
	Benchmark       string     `json:"benchmark"`
	Corpus          beamCorpus `json:"corpus"`
	Arm             string     `json:"arm"`
	QAProvider      string     `json:"qa_provider"`
	QAModel         string     `json:"qa_model"`
	JudgeProvider   string     `json:"judge_provider"`
	JudgeModel      string     `json:"judge_model"`
	ShmemVersion    string     `json:"shmem_version"`
	Project         string     `json:"project"`
	RetrievalArm    string     `json:"retrieval_arm,omitempty"`
	NowPolicy       string     `json:"now_policy"`
	TimestampPolicy string     `json:"timestamp_policy"`
	PromptSet       string     `json:"prompt_set,omitempty"`
	StartedAt       string     `json:"started_at"`
}

type beamAbilitySummary struct {
	Questions int      `json:"questions"`
	Scored    int      `json:"scored"`
	Mean      *float64 `json:"mean"`
	StdErr    *float64 `json:"stderr"`
	Unscored  int      `json:"unscored_nuggets"`
	TauBMean  *float64 `json:"tau_b_mean,omitempty"`
	TauBCount int      `json:"tau_b_count,omitempty"`
}

type beamSummary struct {
	Settings      beamRunSettings               `json:"settings"`
	Conversations int                           `json:"conversations"`
	Questions     int                           `json:"questions"`
	Overall       beamAbilitySummary            `json:"overall"`
	ByAbility     map[string]beamAbilitySummary `json:"by_ability"`
	JudgeCalls    int64                         `json:"judge_calls"`
	JudgeFailures int64                         `json:"judge_failures"`
	ElapsedS      float64                       `json:"elapsed_seconds"`
	FinishedAt    string                        `json:"finished_at"`
}

// --- Judge ---

var beamJSONObject = regexp.MustCompile(`(?s)\{.*\}`)
var beamJSONArray = regexp.MustCompile(`(?s)\[.*\]`)

type beamJudgeStats struct {
	calls    int64
	failures int64
}

func beamStripFence(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

// parseBeamNuggetVerdict pulls {"score", "reason"} out of a judge reply.
// It returns ok=false rather than a score when the reply holds no verdict:
// a judge that did not answer is not a wrong answer.
func parseBeamNuggetVerdict(raw string) (float64, string, bool) {
	s := beamStripFence(raw)
	if s == "" {
		return 0, "", false
	}
	var v struct {
		Score  json.RawMessage `json:"score"`
		Reason string          `json:"reason"`
	}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		m := beamJSONObject.FindString(s)
		if m == "" || json.Unmarshal([]byte(m), &v) != nil {
			return 0, "", false
		}
	}
	if len(v.Score) == 0 {
		return 0, "", false
	}
	score, err := strconv.ParseFloat(strings.Trim(string(v.Score), `"`), 64)
	if err != nil {
		return 0, "", false
	}
	switch {
	case score < 0.25:
		score = 0
	case score < 0.75:
		score = 0.5
	default:
		score = 1
	}
	return score, v.Reason, true
}

func beamJudgeNugget(judgeLLM llm.LLM, question, answer, nugget string, stats *beamJudgeStats) beamNuggetVerdict {
	prompt := beamJudgeSystemPrompt + "\n\n" + beamNuggetJudgePrompt(question, nugget, answer)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		atomic.AddInt64(&stats.calls, 1)
		raw, err := judgeLLM.Generate(prompt)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(1<<attempt) * time.Second)
			continue
		}
		if score, reason, ok := parseBeamNuggetVerdict(raw); ok {
			return beamNuggetVerdict{Nugget: nugget, Score: &score, Reason: reason}
		}
		lastErr = fmt.Errorf("no verdict in judge reply: %.120q", raw)
	}
	atomic.AddInt64(&stats.failures, 1)
	return beamNuggetVerdict{Nugget: nugget, Reason: fmt.Sprintf("unscored: %v", lastErr)}
}

// beamEventOrder computes Kendall tau-b between the order in which the
// answer names the rubric's events and the rubric's own order. Events the
// answer names that match no rubric event are ignored; a rubric event
// named twice counts at its first mention. Fewer than two matched events
// leaves tau undefined (nil).
func beamEventOrder(judgeLLM llm.LLM, answer string, rubric []string, stats *beamJudgeStats) (tau *float64, matched, extracted int) {
	if strings.TrimSpace(answer) == "" || len(rubric) < 2 {
		return nil, 0, 0
	}
	atomic.AddInt64(&stats.calls, 1)
	raw, err := judgeLLM.Generate(beamEventExtractionPrompt(answer))
	if err != nil {
		atomic.AddInt64(&stats.failures, 1)
		return nil, 0, 0
	}
	var events []string
	s := beamStripFence(raw)
	if json.Unmarshal([]byte(s), &events) != nil {
		m := beamJSONArray.FindString(s)
		if m == "" || json.Unmarshal([]byte(m), &events) != nil {
			atomic.AddInt64(&stats.failures, 1)
			return nil, 0, 0
		}
	}
	extracted = len(events)
	seen := make(map[int]bool)
	var order []int // rubric indices in answer order
	for _, e := range events {
		atomic.AddInt64(&stats.calls, 1)
		raw, err := judgeLLM.Generate(beamEventAlignmentPrompt(e, rubric))
		if err != nil {
			atomic.AddInt64(&stats.failures, 1)
			continue
		}
		var v struct {
			Index json.RawMessage `json:"index"`
		}
		s := beamStripFence(raw)
		if json.Unmarshal([]byte(s), &v) != nil {
			m := beamJSONObject.FindString(s)
			if m == "" || json.Unmarshal([]byte(m), &v) != nil {
				continue
			}
		}
		idx, err := strconv.Atoi(strings.Trim(string(v.Index), `"`))
		if err != nil || idx < 0 || idx >= len(rubric) || seen[idx] {
			continue
		}
		seen[idx] = true
		order = append(order, idx)
	}
	matched = len(order)
	if matched < 2 {
		return nil, matched, extracted
	}
	t := kendallTau(order)
	return &t, matched, extracted
}

// kendallTau is Kendall's tau over a sequence of distinct rubric indices in
// answer order against their natural order. With no ties on either side
// tau-b equals tau-a: (concordant - discordant) / (n choose 2).
func kendallTau(order []int) float64 {
	n := len(order)
	if n < 2 {
		return 0
	}
	conc, disc := 0, 0
	for i := 0; i < n; i++ {
		for j := i + 1; j < n; j++ {
			switch {
			case order[i] < order[j]:
				conc++
			case order[i] > order[j]:
				disc++
			}
		}
	}
	pairs := float64(n * (n - 1) / 2)
	return float64(conc-disc) / pairs
}

// --- Arms ---

type beamArmOutcome struct {
	Answer, Raw    string
	PromptChars    int
	FactsConsulted int
	Budget         int
	ClassifiedType string
	Classifier     string
	TimeFiltered   bool
	RetrievalMs    float64
	LatencyMs      float64
	Note           string
	// full arm only: input tokens the model read, and how many of them
	// came from or went into the prompt cache.
	PromptTokens, CacheReadTokens, CacheWriteTokens int
	// ask arm only: the retrieval arm, the facts in the prompt in prompt
	// order, and how many retrieved facts the context budget left out.
	RetrievalArm string
	FactIDs      []string
	FactsDropped int
}

func beamAsk(memDB *db.MemoryDB, qaLLM llm.LLM, question string, now time.Time) (beamArmOutcome, error) {
	var out beamArmOutcome
	start := time.Now()
	// The retrieval arm (SHMEM_TEST_RETRIEVAL_ARM) picks Ask's Experiment;
	// SHMEM_QA_MAX_FACTS pins the budget inside Ask.
	a, askErr := askProduction(memDB, qaLLM, question, now)
	out.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	res := a.Res
	out.Answer = a.Answer
	out.Raw = a.Raw
	out.PromptChars = len(a.Prompt)
	out.FactsConsulted = res.FactsConsulted
	out.Budget = a.Budget
	out.ClassifiedType = string(res.QuestionType)
	out.Classifier = a.Classifier
	out.TimeFiltered = a.TimeFiltered
	out.RetrievalMs = res.RetrievalMs
	out.RetrievalArm = a.Arm
	out.FactIDs = res.FactIDs
	out.FactsDropped = res.FactsDropped
	if errors.Is(askErr, llm.ErrOutputBudgetExhausted) {
		out.Answer = ""
		out.Note = qaNoteBudgetExhausted
		return out, nil
	}
	if askErr != nil {
		return out, fmt.Errorf("ask: %w", askErr)
	}
	return out, nil
}

// beamNoContext answers from the question alone with the same shmem prompt
// the ask arm uses (chat prompt, empty context, the classifier's type).
func beamNoContext(qaLLM llm.LLM, question string, now time.Time) (beamArmOutcome, error) {
	var out beamArmOutcome
	qt := qa.ClassifyQuestion(question)
	prompt := qa.BuildPrompt(question, "", qt, now.Format("2006/01/02"), false)
	out.PromptChars = len(prompt)
	out.ClassifiedType = string(qt)
	out.Classifier = "regex"
	start := time.Now()
	raw, err := qaLLM.Generate(prompt)
	out.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	out.Raw = raw
	if errors.Is(err, llm.ErrOutputBudgetExhausted) {
		out.Note = qaNoteBudgetExhausted
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("QA call: %w", err)
	}
	out.Answer = qa.ExtractAnswer(raw, qt)
	return out, nil
}

// --- Stores ---

// beamStore returns a path holding the conversation's store, building it if
// needed. With BEAM_STORE_CACHE the store is kept under
// <cache>/<bucket>/<conversation_id>/ and reused by later runs and arms; a
// ".complete" marker says the build finished.
func beamStore(t *testing.T, conv beamConversation, facts []types.Fact, cacheRoot string) (string, float64, error) {
	var dir string
	if cacheRoot != "" {
		// "turnids": stores built with the replay's turn-keyed fact ids
		// (assignTurnIDs). Stores from before had random ids, so their
		// ranking ties break differently; they must not be reused.
		dir = filepath.Join(cacheRoot, "turnids", conv.Bucket, conv.ConversationID)
		if _, err := os.Stat(filepath.Join(dir, ".complete")); err == nil {
			return dir, 0, nil
		}
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", 0, err
		}
	} else {
		dir = t.TempDir()
	}
	start := time.Now()
	memDB, err := db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		return "", 0, fmt.Errorf("create store: %w", err)
	}
	if _, err := memDB.InsertBatch(facts); err != nil {
		memDB.Close()
		return "", 0, fmt.Errorf("insert: %w", err)
	}
	if err := memDB.Save(); err != nil {
		memDB.Close()
		return "", 0, fmt.Errorf("save: %w", err)
	}
	memDB.Close()
	ingestMs := float64(time.Since(start).Microseconds()) / 1000.0
	if cacheRoot != "" {
		if err := os.WriteFile(filepath.Join(dir, ".complete"), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
			return "", 0, err
		}
	}
	return dir, ingestMs, nil
}

// --- The run ---

func beamEnv(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func beamEnvInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func shmemVersionString() string {
	out, err := exec.Command("git", "describe", "--tags", "--always", "--dirty").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func beamMean(vals []float64) (mean, stderr *float64) {
	n := float64(len(vals))
	if n == 0 {
		return nil, nil
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	m := sum / n
	if n < 2 {
		return &m, nil
	}
	ss := 0.0
	for _, v := range vals {
		ss += (v - m) * (v - m)
	}
	se := math.Sqrt(ss/(n-1)) / math.Sqrt(n)
	return &m, &se
}

func summarizeBEAM(results []beamConversationResult) (beamAbilitySummary, map[string]beamAbilitySummary, int) {
	byAbility := make(map[string][]beamQuestionResult)
	var all []beamQuestionResult
	for _, c := range results {
		for _, q := range c.Questions {
			byAbility[q.Ability] = append(byAbility[q.Ability], q)
			all = append(all, q)
		}
	}
	summ := func(qs []beamQuestionResult) beamAbilitySummary {
		s := beamAbilitySummary{Questions: len(qs)}
		var scores, taus []float64
		for _, q := range qs {
			s.Unscored += q.Unscored
			if q.Score != nil {
				scores = append(scores, *q.Score)
			}
			if q.TauB != nil {
				taus = append(taus, *q.TauB)
			}
		}
		s.Scored = len(scores)
		s.Mean, s.StdErr = beamMean(scores)
		if len(taus) > 0 {
			s.TauBMean, _ = beamMean(taus)
			s.TauBCount = len(taus)
		}
		return s
	}
	out := make(map[string]beamAbilitySummary, len(byAbility))
	for ability, qs := range byAbility {
		out[ability] = summ(qs)
	}
	return summ(all), out, len(all)
}

func TestBEAM(t *testing.T) {
	path := os.Getenv("BEAM_PATH")
	if path == "" {
		t.Skip("BEAM_PATH not set (directory holding <bucket>.jsonl from scripts/export-beam.py)")
	}
	outputDir := os.Getenv("BEAM_OUTPUT")
	if outputDir == "" {
		t.Skip("BEAM_OUTPUT not set (directory for per-conversation results and summary.json)")
	}
	bucket := beamEnv("BEAM_BUCKET", "100K")
	arm := beamEnv("BEAM_ARM", "ask")
	if arm != "ask" && arm != "none" && arm != "full" {
		t.Fatalf("BEAM_ARM must be ask, none or full, got %q", arm)
	}
	project := beamEnv("BEAM_PROJECT", "beam")
	retrievalArmName := ""
	if arm == "ask" {
		retrievalArmName = requireRetrievalArm(t)
	}
	ids := loadQuestionIDs(t)
	qaProvider := beamEnv("BEAM_QA_PROVIDER", "anthropic")
	qaModel := beamEnv("BEAM_QA_MODEL", "claude-haiku-5-5")
	judgeProvider := beamEnv("BEAM_JUDGE_PROVIDER", "anthropic")
	judgeModel := beamEnv("BEAM_JUDGE_MODEL", "claude-sonnet-5")
	limit := beamEnvInt("BEAM_LIMIT", 0)
	questionsPerConv := beamEnvInt("BEAM_QUESTIONS", 0)
	concurrency := beamEnvInt("BEAM_CONCURRENCY", 4)
	judgeParallel := beamEnvInt("BEAM_JUDGE_PARALLEL", 6)
	cacheRoot := os.Getenv("BEAM_STORE_CACHE")

	convs, corpus := loadBEAM(t, path, bucket)
	if limit > 0 && limit < len(convs) {
		convs = convs[:limit]
	}
	if questionsPerConv > 0 {
		for i := range convs {
			if questionsPerConv < len(convs[i].Questions) {
				convs[i].Questions = convs[i].Questions[:questionsPerConv]
			}
		}
	}

	// SHMEM_TEST_QUESTION_IDS keeps the listed questions, by the replay's
	// id "<conversation_id>-q<index>"; a conversation with none is skipped.
	// selected[i] is conversation i's kept question indexes.
	selected := make([]map[int]bool, len(convs))
	kept := convs[:0]
	for _, c := range convs {
		sel := map[int]bool{}
		for qi := range c.Questions {
			if ids.want(fmt.Sprintf("%s-q%d", c.ConversationID, qi)) {
				sel[qi] = true
			}
		}
		if len(sel) > 0 {
			selected[len(kept)] = sel
			kept = append(kept, c)
		}
	}
	convs = kept
	ids.requireSomeSelected(t)

	runDir := filepath.Join(outputDir, fmt.Sprintf("beam-%s-%s", bucket, arm))
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("create %s: %v", runDir, err)
	}

	settings := beamRunSettings{
		Benchmark:       "beam",
		Corpus:          corpus,
		Arm:             arm,
		QAProvider:      qaProvider,
		QAModel:         qaModel,
		JudgeProvider:   judgeProvider,
		JudgeModel:      judgeModel,
		ShmemVersion:    shmemVersionString(),
		Project:         project,
		RetrievalArm:    retrievalArmName,
		NowPolicy:       "last batch anchor + 1 day",
		TimestampPolicy: "batch anchor forward-filled, +1s per turn in transcript order",
		PromptSet:       os.Getenv("SHMEM_QA_PROMPT_FILE"),
		StartedAt:       time.Now().UTC().Format(time.RFC3339),
	}

	t.Logf("BEAM %s, arm=%s, %d conversations", bucket, arm, len(convs))
	t.Logf("  corpus  %s sha256=%s", corpus.Path, corpus.Digest[:12])
	t.Logf("  QA      %s/%s   judge %s/%s", qaProvider, qaModel, judgeProvider, judgeModel)
	t.Logf("  shmem   %s   project=%s", settings.ShmemVersion, project)
	t.Logf("  output  %s", runDir)

	// Before the clients: they take their HTTP transport when built.
	finishUsage := installUsageMeter(t, fmt.Sprintf("beam-%s-%s", bucket, arm))
	qaLLM, err := benchNewLLM(llm.ProviderConfig{Provider: qaProvider, Model: qaModel, MaxTokens: 4096}, "reader")
	if err != nil {
		t.Fatalf("QA LLM: %v", err)
	}
	var full *fullContextLLM
	if arm == "full" {
		full, err = newFullContextLLM(qaProvider, qaModel, 4096)
		if err != nil {
			t.Fatalf("full arm: %v", err)
		}
	}
	judgeLLM, err := benchNewLLM(llm.ProviderConfig{Provider: judgeProvider, Model: judgeModel, MaxTokens: 2048}, "judge")
	if err != nil {
		t.Fatalf("judge LLM: %v", err)
	}

	var stats beamJudgeStats
	started := time.Now()
	results := make([]beamConversationResult, len(convs))
	var resumed int64

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var failed int64
	for i := range convs {
		conv := convs[i]
		outPath := filepath.Join(runDir, conv.ConversationID+".json")
		if data, err := os.ReadFile(outPath); err == nil {
			var prev beamConversationResult
			if json.Unmarshal(data, &prev) == nil && len(prev.Questions) == len(selected[i]) {
				results[i] = prev
				atomic.AddInt64(&resumed, 1)
				continue
			}
		}
		wg.Add(1)
		sem <- struct{}{}
		sel := selected[i]
		go func(i int, conv beamConversation, outPath string) {
			defer wg.Done()
			defer func() { <-sem }()
			res, err := runBEAMConversation(t, conv, arm, project, cacheRoot, qaLLM, judgeLLM, full, judgeParallel, &stats,
				func(qi int) bool { return sel[qi] })
			if err != nil {
				t.Logf("conversation %s: %v (not recorded; rerun to retry)", conv.ConversationID, err)
				atomic.AddInt64(&failed, 1)
				return
			}
			data, _ := json.MarshalIndent(res, "", "  ")
			if err := os.WriteFile(outPath, data, 0o644); err != nil {
				t.Logf("write %s: %v", outPath, err)
			}
			results[i] = res
			overall, _, _ := summarizeBEAM([]beamConversationResult{res})
			mean := math.NaN()
			if overall.Mean != nil {
				mean = *overall.Mean
			}
			t.Logf("  conv %-4s %5d facts  ingest %6.0fms  %2d questions  mean %.3f  unscored %d",
				conv.ConversationID, res.Facts, res.IngestMs, len(res.Questions), mean, overall.Unscored)
		}(i, conv, outPath)
	}
	wg.Wait()

	var done []beamConversationResult
	for _, r := range results {
		if r.ConversationID != "" {
			done = append(done, r)
		}
	}
	overall, byAbility, nq := summarizeBEAM(done)
	summary := beamSummary{
		Settings:      settings,
		Conversations: len(done),
		Questions:     nq,
		Overall:       overall,
		ByAbility:     byAbility,
		JudgeCalls:    atomic.LoadInt64(&stats.calls),
		JudgeFailures: atomic.LoadInt64(&stats.failures),
		ElapsedS:      time.Since(started).Seconds(),
		FinishedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	data, _ := json.MarshalIndent(summary, "", "  ")
	if err := os.WriteFile(filepath.Join(runDir, "summary.json"), data, 0o644); err != nil {
		t.Fatalf("write summary: %v", err)
	}

	t.Logf("BEAM %s arm=%s: %d conversations (%d resumed, %d failed), %d questions",
		bucket, arm, len(done), resumed, failed, nq)
	finishUsage(nq)
	if overall.Mean != nil {
		se := 0.0
		if overall.StdErr != nil {
			se = *overall.StdErr
		}
		t.Logf("  overall %.4f ± %.4f (stderr), %d scored, %d unscored nuggets", *overall.Mean, se, overall.Scored, overall.Unscored)
	}
	abilities := make([]string, 0, len(byAbility))
	for a := range byAbility {
		abilities = append(abilities, a)
	}
	sort.Strings(abilities)
	for _, a := range abilities {
		s := byAbility[a]
		line := fmt.Sprintf("  %-26s n=%-3d", a, s.Questions)
		if s.Mean != nil {
			line += fmt.Sprintf(" mean %.4f", *s.Mean)
		}
		if s.TauBMean != nil {
			line += fmt.Sprintf("  tau-b %.3f (n=%d)", *s.TauBMean, s.TauBCount)
		}
		t.Log(line)
	}
	t.Logf("  judge calls %d, failures %d, elapsed %.0fs", summary.JudgeCalls, summary.JudgeFailures, summary.ElapsedS)
	if failed > 0 {
		t.Errorf("%d conversations failed; rerun with the same BEAM_OUTPUT to retry them", failed)
	}
}

func runBEAMConversation(t *testing.T, conv beamConversation, arm, project, cacheRoot string,
	qaLLM, judgeLLM llm.LLM, full *fullContextLLM, judgeParallel int, stats *beamJudgeStats,
	selected func(qi int) bool) (beamConversationResult, error) {

	facts, fallbackTurns := beamStoreFacts(conv, project)
	chars := 0
	for _, f := range facts {
		chars += len(f.Content)
	}
	now := beamLastAnchor(conv)
	res := beamConversationResult{
		ConversationID: conv.ConversationID,
		Bucket:         conv.Bucket,
		Arm:            arm,
		Facts:          len(facts),
		Chars:          chars,
		FallbackTurns:  fallbackTurns,
		Now:            now.Format("2006-01-02"),
	}

	var memDB *db.MemoryDB
	if arm == "ask" {
		dir, ingestMs, err := beamStore(t, conv, facts, cacheRoot)
		if err != nil {
			return res, err
		}
		res.IngestMs = ingestMs
		memDB, err = db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
		if err != nil {
			return res, fmt.Errorf("open store: %w", err)
		}
		defer memDB.Close()
	}

	// The full arm sends the whole history in one cached block. Count it
	// once against the window; over-window conversations are recorded, not
	// truncated, and none of their questions is sent.
	var history string
	if arm == "full" {
		history = fullContextHistory(facts)
		if len(conv.Questions) > 0 {
			n, fits, err := fullContextFits(full, history, conv.Questions[0].Question, now)
			if err != nil {
				return res, fmt.Errorf("count history tokens: %w", err)
			}
			res.HistoryTokens = n
			res.ExceedsWindow = !fits
			if !fits {
				t.Logf("  conv %-4s history %d tokens exceeds the %d window: %d questions unscored",
					conv.ConversationID, n, fullContextWindow, len(conv.Questions))
			}
		}
	}

	for qi, q := range conv.Questions {
		if !selected(qi) {
			continue
		}
		var out beamArmOutcome
		var err error
		switch {
		case arm == "ask":
			out, err = beamAsk(memDB, qaLLM, q.Question, now)
		case arm == "full" && res.ExceedsWindow:
			out = beamArmOutcome{
				FactsConsulted: len(facts), Budget: len(facts),
				Note: fmt.Sprintf("%s: %d tokens > %d", qaNoteExceedsWindow, res.HistoryTokens, fullContextWindow),
			}
		case arm == "full":
			out, err = beamFullContext(full, history, len(facts), q.Question, now)
		default:
			out, err = beamNoContext(qaLLM, q.Question, now)
		}
		if err != nil {
			return res, fmt.Errorf("question %d (%s): %w", qi, q.Type, err)
		}

		qr := beamQuestionResult{
			Benchmark:        "beam",
			Bucket:           conv.Bucket,
			ConversationID:   conv.ConversationID,
			QuestionID:       fmt.Sprintf("%s:%s:%s:%d", conv.Bucket, conv.ConversationID, q.Type, qi),
			Ability:          q.Type,
			Question:         q.Question,
			Arm:              arm,
			HaystackFacts:    len(facts),
			HaystackChars:    chars,
			Answer:           out.Answer,
			RawResponse:      out.Raw,
			PromptChars:      out.PromptChars,
			FactsConsulted:   out.FactsConsulted,
			Budget:           out.Budget,
			ClassifiedType:   out.ClassifiedType,
			Classifier:       out.Classifier,
			TimeFiltered:     out.TimeFiltered,
			RetrievalMs:      out.RetrievalMs,
			QALatencyMs:      out.LatencyMs,
			QANote:           out.Note,
			PromptTokens:     out.PromptTokens,
			CacheReadTokens:  out.CacheReadTokens,
			CacheWriteTokens: out.CacheWriteTokens,
			ReplayID:         fmt.Sprintf("%s-q%d", conv.ConversationID, qi),
			RetrievalArm:     out.RetrievalArm,
			FactIDs:          out.FactIDs,
			FactsDropped:     out.FactsDropped,
			ScoreMethod:      "nugget_mean",
		}

		if res.ExceedsWindow {
			// Nothing was asked, so nothing is judged: every nugget is
			// unscored with the reason, and the mean stays nil.
			for _, nugget := range q.Rubric {
				qr.Nuggets = append(qr.Nuggets, beamNuggetVerdict{Nugget: nugget, Reason: out.Note})
			}
			qr.Unscored = len(q.Rubric)
			if q.Type == "event_ordering" {
				qr.ScoreMethod = "nugget_mean+tau_b"
			}
			res.Questions = append(res.Questions, qr)
			continue
		}

		// Judge every nugget, a few at a time.
		judgeStart := time.Now()
		verdicts := make([]beamNuggetVerdict, len(q.Rubric))
		jsem := make(chan struct{}, judgeParallel)
		var jwg sync.WaitGroup
		for ni, nugget := range q.Rubric {
			jwg.Add(1)
			jsem <- struct{}{}
			go func(ni int, nugget string) {
				defer jwg.Done()
				defer func() { <-jsem }()
				verdicts[ni] = beamJudgeNugget(judgeLLM, q.Question, out.Answer, nugget, stats)
			}(ni, nugget)
		}
		jwg.Wait()
		qr.Nuggets = verdicts
		var scores []float64
		for _, v := range verdicts {
			if v.Score == nil {
				qr.Unscored++
				continue
			}
			scores = append(scores, *v.Score)
		}
		qr.Score, _ = beamMean(scores)
		if q.Type == "event_ordering" {
			qr.TauB, qr.TauMatched, qr.TauExtracted = beamEventOrder(judgeLLM, out.Answer, q.Rubric, stats)
			qr.ScoreMethod = "nugget_mean+tau_b"
		}
		qr.JudgeLatencyMs = float64(time.Since(judgeStart).Microseconds()) / 1000.0
		res.Questions = append(res.Questions, qr)
	}
	return res, nil
}

// --- Offline checks (no API key, run in CI) ---

func TestBEAMForwardFillAnchors(t *testing.T) {
	conv := beamConversation{
		ConversationID: "x", Bucket: "100K",
		Batches: [][]beamTurn{
			{{Role: "user", Content: "a", TimeAnchor: "March-15-2024"}, {Role: "assistant", Content: "b"}},
			{{Role: "user", Content: "c", TimeAnchor: "April-05-2024"}, {Role: "assistant", Content: "d"}, {Role: "user", Content: "e"}},
			{{Role: "user", Content: "f"}}, // no anchor: inherits April 5
		},
	}
	facts, _, fallback := beamFacts(conv, "beam")
	if fallback != 0 {
		t.Fatalf("fallback turns = %d, want 0", fallback)
	}
	want := []string{
		"2024-03-15T00:00:00Z", "2024-03-15T00:00:01Z",
		"2024-04-05T00:00:00Z", "2024-04-05T00:00:01Z", "2024-04-05T00:00:02Z",
		"2024-04-05T00:00:00Z",
	}
	if len(facts) != len(want) {
		t.Fatalf("got %d facts, want %d", len(facts), len(want))
	}
	for i, f := range facts {
		if got := f.Timestamp.UTC().Format(time.RFC3339); got != want[i] {
			t.Errorf("fact %d timestamp %s, want %s", i, got, want[i])
		}
		if f.Project != "beam" || f.Metadata["project"] != "beam" {
			t.Errorf("fact %d not tagged project=beam", i)
		}
	}
	if facts[0].Metadata["session_id"] == facts[2].Metadata["session_id"] {
		t.Errorf("batches must be distinct sessions")
	}
	if now := beamLastAnchor(conv).Format("2006-01-02"); now != "2024-04-06" {
		t.Errorf("now = %s, want 2024-04-06", now)
	}
	if !strings.HasPrefix(facts[0].Content, "[user] ") {
		t.Errorf("content should carry the role: %q", facts[0].Content)
	}
}

func TestBEAMKendallTau(t *testing.T) {
	cases := []struct {
		order []int
		want  float64
	}{
		{[]int{0, 1, 2, 3}, 1},
		{[]int{3, 2, 1, 0}, -1},
		{[]int{0, 2, 1, 3}, 2.0 / 3}, // one discordant pair of six
		{[]int{1, 0}, -1},
	}
	for _, c := range cases {
		if got := kendallTau(c.order); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("tau(%v) = %v, want %v", c.order, got, c.want)
		}
	}
}

func TestBEAMParseNuggetVerdict(t *testing.T) {
	cases := []struct {
		raw   string
		score float64
		ok    bool
	}{
		{`{"score": 1.0, "reason": "present"}`, 1, true},
		{"```json\n{\"score\": 0.5, \"reason\": \"partial\"}\n```", 0.5, true},
		{`Here is my verdict: {"score": 0, "reason": "missing"} thanks`, 0, true},
		{`{"score": "1", "reason": "quoted"}`, 1, true},
		{``, 0, false},
		{`I cannot evaluate this.`, 0, false},
		{`{"reason": "no score"}`, 0, false},
	}
	for _, c := range cases {
		score, _, ok := parseBeamNuggetVerdict(c.raw)
		if ok != c.ok || (ok && score != c.score) {
			t.Errorf("parse(%q) = (%v, %v), want (%v, %v)", c.raw, score, ok, c.score, c.ok)
		}
	}
}

func TestBEAMAnchorLayouts(t *testing.T) {
	for _, s := range []string{"March-15-2024", "April-05-2024", "2024-04-25"} {
		if _, ok := parseBeamAnchor(s); !ok {
			t.Errorf("anchor %q did not parse", s)
		}
	}
	if _, ok := parseBeamAnchor(""); ok {
		t.Errorf("empty anchor parsed")
	}
}
