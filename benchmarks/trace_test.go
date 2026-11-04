package benchmarks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// questionTraceSchema is bumped when a reader would need to change.
const questionTraceSchema = 1

// traceFact is one retrieved fact as the reader saw it, with the rank and
// score that put it there and whether it was gold.
//
// Score answers the question rank cannot: "the gold fact was not retrieved"
// is a dead end, "the gold fact scored 0.31 against a cut of 0.44" is a lead.
type traceFact struct {
	Rank       int     `json:"rank"` // 1-based
	Score      float64 `json:"score"`
	ScoreKnown bool    `json:"score_known"` // false when the path did not rank
	SessionID  string  `json:"session_id"`
	TurnIdx    int     `json:"turn_idx"`
	Timestamp  string  `json:"timestamp"`
	GoldTurn   bool    `json:"gold_session"` // came from an answer session
	Content    string  `json:"content"`
}

// traceTokens carries an explicit source, because estimates and billed counts
// are not interchangeable. llm.LLM.Generate returns text only, so the
// sequential and parallel paths can only estimate; the batch path has real
// usage. Mixing the two silently is the error class that turned a 9x token
// ratio into a claimed 23x.
type traceTokens struct {
	Source     string `json:"source"` // "estimate" | "api_usage"
	ContextEst int    `json:"context_estimated"`
	PromptEst  int    `json:"prompt_estimated"`
	QAInput    int64  `json:"qa_input,omitempty"`
	QAOutput   int64  `json:"qa_output,omitempty"`
}

// traceRun is the run-level context every trace in a directory shares.
type traceRun struct {
	Corpus           corpusInfo
	Model            string
	ModelID          string
	Provider         string
	JudgeModel       string
	ExecutionPath    string // "sequential" | "parallel" | "batch"
	ArmMode          string // "retrieval" | "no_context" | "full_context" | "ask"
	Chronological    bool
	ChatPrompt       bool // hand-assembled arms built the chat prompt (concise=false)
	NoTimeFilter     bool // ask arm skipped Ask's time-filtered recall
	ConcisePrompt    bool // ask arm had Ask build the concise (benchmark) prompt
	BudgetMode       string
	ScoreCombination string
	FilterDigest     string
	StartedAt        string
	// PromptSet is tagged so _run.json carries it under the same key as the
	// per-question traces and the result file.
	PromptSet promptInfo `json:"prompt_set"`
}

// questionTrace is one question end to end. Run identity is duplicated into
// every file on purpose: a single trace handed to someone else must be
// interpretable without the directory it came from.
type questionTrace struct {
	SchemaVersion int    `json:"schema_version"`
	Status        string `json:"status"` // "pending_qa" | "complete" | "qa_error"

	Corpus           corpusInfo `json:"corpus"`
	Model            string     `json:"model"`
	ModelID          string     `json:"model_id"`
	Provider         string     `json:"provider"`
	JudgeModel       string     `json:"judge_model"`
	ExecutionPath    string     `json:"execution_path"`
	ArmMode          string     `json:"arm_mode"`
	Chronological    bool       `json:"chronological_facts"`
	ChatPrompt       bool       `json:"chat_prompt"`
	NoTimeFilter     bool       `json:"no_time_filter"`
	ConcisePrompt    bool       `json:"concise_prompt"`
	BudgetMode       string     `json:"budget_mode"`
	Budget           int        `json:"budget"`
	ScoreCombination string     `json:"score_combination"`
	FilterDigest     string     `json:"filter_digest"`
	PromptSet        promptInfo `json:"prompt_set"`
	RunStartedAt     string     `json:"run_started_at"`

	QuestionID   string `json:"question_id"`
	QuestionType string `json:"question_type"`
	// GoldType is the dataset's type mapped to the QuestionType the
	// fixed-cap arms prompt with; ClassifiedType is what qa.ClassifyQuestion
	// chose, set only on the ask arm. Together they read classifier accuracy
	// off a directory of traces.
	GoldType       string `json:"gold_type"`
	ClassifiedType string `json:"classified_type,omitempty"`
	// TimeFiltered: the ask arm answered from Ask's time-filtered recall
	// (the question carried a time phrase and the window was not empty).
	TimeFiltered bool `json:"time_filtered,omitempty"`
	// Classifier names what chose ClassifiedType: regex, llm, or
	// llm-fallback-regex (SHMEM_QA_CLASSIFIER).
	Classifier       string   `json:"classifier,omitempty"`
	Question         string   `json:"question"`
	QuestionDate     string   `json:"question_date"`
	GroundTruth      string   `json:"ground_truth"`
	AnswerSessionIDs []string `json:"answer_session_ids"`

	HaystackSessions int         `json:"haystack_sessions"`
	HaystackTurns    int         `json:"haystack_turns"`
	Facts            []traceFact `json:"facts"`
	Recall           float64     `json:"recall"`
	RetrievalMs      float64     `json:"retrieval_latency_ms"`

	QAPrompt    string  `json:"qa_prompt"`
	QARaw       string  `json:"qa_raw_response"`
	QAAnswer    string  `json:"qa_extracted_answer"`
	QALatencyMs float64 `json:"qa_latency_ms"`
	QAError     string  `json:"qa_error,omitempty"`
	// QANote explains an empty answer that is not an error, e.g. "output
	// budget exhausted": the model was cut off rather than answering nothing.
	QANote string `json:"qa_note,omitempty"`

	JudgePrompt    string  `json:"judge_prompt"`
	JudgeRaw       string  `json:"judge_raw_response"`
	JudgeVerdict   bool    `json:"judge_verdict"`
	JudgeRationale string  `json:"judge_rationale"`
	JudgeSource    string  `json:"judge_source"`
	JudgeLatencyMs float64 `json:"judge_latency_ms"`

	Tokens traceTokens `json:"tokens"`
}

func newQuestionTrace(run traceRun, item longMemEvalItem, budget int) *questionTrace {
	turns := 0
	for _, sess := range item.HaystackSessions {
		turns += len(sess)
	}
	return &questionTrace{
		SchemaVersion:    questionTraceSchema,
		Status:           "pending_qa",
		Corpus:           run.Corpus,
		Model:            run.Model,
		ModelID:          run.ModelID,
		Provider:         run.Provider,
		JudgeModel:       run.JudgeModel,
		ExecutionPath:    run.ExecutionPath,
		ArmMode:          run.ArmMode,
		Chronological:    run.Chronological,
		ChatPrompt:       run.ChatPrompt,
		NoTimeFilter:     run.NoTimeFilter,
		ConcisePrompt:    run.ConcisePrompt,
		BudgetMode:       run.BudgetMode,
		Budget:           budget,
		ScoreCombination: run.ScoreCombination,
		FilterDigest:     run.FilterDigest,
		PromptSet:        run.PromptSet,
		RunStartedAt:     run.StartedAt,
		QuestionID:       item.QuestionID,
		QuestionType:     item.QuestionType,
		GoldType:         string(mapQuestionType(item.QuestionType)),
		Question:         item.Question,
		QuestionDate:     item.QuestionDate,
		GroundTruth:      item.answerString(),
		AnswerSessionIDs: item.AnswerSessionIDs,
		HaystackSessions: len(item.HaystackSessions),
		HaystackTurns:    turns,
	}
}

// recordRetrieval captures the facts the reader was handed. The ablation arms
// pass a synthetic result so every arm produces the same trace shape.
func (tr *questionTrace) recordRetrieval(item longMemEvalItem, facts []types.Fact, scores []float64, recall, latencyMs float64) {
	if tr == nil {
		return
	}
	gold := make(map[string]bool, len(item.AnswerSessionIDs))
	for _, sid := range item.AnswerSessionIDs {
		gold[sid] = true
	}

	tr.Recall = recall
	tr.RetrievalMs = latencyMs
	tr.Facts = make([]traceFact, 0, len(facts))
	for i, f := range facts {
		tf := traceFact{
			Rank:      i + 1,
			SessionID: f.Metadata["session_id"],
			Timestamp: f.Timestamp.Format(time.RFC3339),
			Content:   f.Content,
			TurnIdx:   -1,
		}
		if n, err := strconv.Atoi(f.Metadata["turn_idx"]); err == nil {
			tf.TurnIdx = n
		}
		tf.GoldTurn = gold[tf.SessionID]
		if i < len(scores) {
			tf.Score = scores[i]
			tf.ScoreKnown = true
		}
		tr.Facts = append(tr.Facts, tf)
	}
}

// recordAsk captures what qa.Pipeline.Ask consulted. Ask returns no scores,
// so, as on the chrono and ablation arms, every score is unknown.
func (tr *questionTrace) recordAsk(item longMemEvalItem, a askOutcome) {
	if tr == nil {
		return
	}
	tr.recordRetrieval(item, a.Facts, nil, a.Recall, a.RetrievalMs)
	tr.Budget = a.Budget
	tr.ClassifiedType = a.ClassifiedType
	tr.Classifier = a.Classifier
	tr.TimeFiltered = a.TimeFiltered
}

func (tr *questionTrace) recordQA(out qaOutcome, err error) {
	if tr == nil {
		return
	}
	tr.QAPrompt = out.Prompt
	tr.QARaw = out.Raw
	tr.QAAnswer = out.Answer
	tr.QALatencyMs = out.LatencyMs
	tr.QANote = out.Note
	tr.Tokens.Source = "estimate"
	tr.Tokens.PromptEst = types.EstimateTokens(out.Prompt)
	tr.Tokens.ContextEst = types.EstimateTokens(qaContextOnly(out.Prompt))
	if err != nil {
		tr.Status = "qa_error"
		tr.QAError = err.Error()
	}
}

func (tr *questionTrace) recordJudge(out judgeOutcome) {
	if tr == nil {
		return
	}
	tr.JudgePrompt = out.Prompt
	tr.JudgeRaw = out.Raw
	tr.JudgeVerdict = out.Correct
	tr.JudgeRationale = out.Rationale
	tr.JudgeSource = out.Source
	tr.JudgeLatencyMs = out.LatencyMs
	if tr.Status != "qa_error" {
		tr.Status = "complete"
	}
}

// recordBatchUsage replaces the estimate with the counts Anthropic billed.
func (tr *questionTrace) recordBatchUsage(in, out int64) {
	if tr == nil {
		return
	}
	tr.Tokens.Source = "api_usage"
	tr.Tokens.QAInput = in
	tr.Tokens.QAOutput = out
}

// qaContextOnly is a rough slice of the prompt's context block, used only for
// the estimate; it is not a parser and does not need to be exact.
func qaContextOnly(prompt string) string {
	if i := strings.Index(prompt, "\n\n"); i > 0 && i < len(prompt) {
		return prompt[i:]
	}
	return prompt
}

// --- writer ---

// traceWriter writes one JSON file per question.
//
// Not one appended file per model, for reasons rooted in the machinery around
// it: saveStudyResults rewrites the whole result file every 10 completions and
// a full-context trace is most of a megabyte, so inlining traces would turn
// each save into a multi-hundred-megabyte rewrite; resume is keyed by question
// id, so one file per id makes "trace exists" and "answer exists" the same
// predicate; a .tmp that never got renamed is simply absent, whereas a torn
// line poisons a shared stream; and the batch path has to rewrite a record
// in place when its second phase lands.
//
// A nil *traceWriter is a working no-op, so call sites need no branches.
type traceWriter struct {
	dir   string
	model string
}

func (tw *traceWriter) enabled() bool { return tw != nil }

func (tw *traceWriter) write(t *testing.T, tr *questionTrace) {
	if tw == nil || tr == nil {
		return
	}
	dir := filepath.Join(tw.dir, tw.model)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Logf("WARN: trace dir %s: %v", dir, err)
		return
	}
	data, err := json.MarshalIndent(tr, "", "  ")
	if err != nil {
		t.Logf("WARN: marshal trace %s: %v", tr.QuestionID, err)
		return
	}
	final := filepath.Join(dir, safeFileName(tr.QuestionID)+".json")
	tmp := final + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Logf("WARN: write trace %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, final); err != nil {
		t.Logf("WARN: rename trace %s: %v", tmp, err)
	}
}

// safeFileName keeps a question id from escaping the trace directory. Ids are
// corpus-controlled, so this is cheap insurance rather than a known problem.
func safeFileName(id string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, id)
	if cleaned == "" || strings.Trim(cleaned, ".") == "" {
		return "unnamed"
	}
	return cleaned
}

// writeRunManifest describes the run once, so a directory of traces is
// self-describing and a second run against a different corpus can be refused
// rather than silently interleaved.
func (tw *traceWriter) writeRunManifest(t *testing.T, run traceRun) {
	if tw == nil {
		return
	}
	dir := filepath.Join(tw.dir, tw.model)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Logf("WARN: trace dir %s: %v", dir, err)
		return
	}
	path := filepath.Join(dir, "_run.json")

	if existing, err := os.ReadFile(path); err == nil {
		var prev traceRun
		if json.Unmarshal(existing, &prev) == nil && prev.Corpus.Digest != "" &&
			prev.Corpus.Digest != run.Corpus.Digest {
			t.Fatalf("%s holds traces from corpus %s but this run uses %s.\n"+
				"Mixing corpora in one trace directory makes the traces incomparable; use a new directory.",
				dir, prev.Corpus.Name, run.Corpus.Name)
		}
	}

	data, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Logf("WARN: write %s: %v", path, err)
	}
}

// --- gating ---

const defaultTraceMax = 50

// newTraceWriter returns nil unless tracing is both requested and safe.
//
// The safety rules are refusals, not warnings. benchmarks/README.md warns that
// result files capture prompts and answers verbatim, so a run against a real
// store writes that store's contents to disk readably; a t.Logf saying so
// scrolls past under 500 questions of progress output. A cap would not help
// either, since it still writes N verbatim transcripts and picks N
// arbitrarily. Refusing costs nothing because it happens before any spend.
func newTraceWriter(t *testing.T, model string, filter *questionFilter) *traceWriter {
	t.Helper()

	dir := os.Getenv("SHMEM_BENCH_TRACE_DIR")
	if dir == "" {
		return nil
	}
	requireTraceIsSafe(t, filter)
	return &traceWriter{dir: dir, model: model}
}

// requireTraceIsSafe validates the tracing setup. Called once from
// TestLongMemEvalStudy before the DB prebuild, so a misconfigured run fails in
// a second rather than after building 500 stores, and again from
// newTraceWriter so the rules hold for any future caller.
func requireTraceIsSafe(t *testing.T, filter *questionFilter) {
	t.Helper()

	dir := os.Getenv("SHMEM_BENCH_TRACE_DIR")
	if dir == "" {
		return
	}

	if filter == nil {
		t.Fatalf("SHMEM_BENCH_TRACE_DIR is set but LONGMEMEVAL_ID_FILE is not.\n"+
			"Full traces record the prompt and every retrieved fact verbatim, so a\n"+
			"500-question run would write the whole corpus to %s in readable form.\n"+
			"Tracing is therefore limited to an explicit, reviewed list of question ids.\n"+
			"A limited or stratified run is NOT a substitute: its ids are implicit, so\n"+
			"nobody reviewed what would be written.", dir)
	}

	if max := traceMax(t); len(filter.IDs) > max {
		t.Fatalf("question filter lists %d ids but SHMEM_BENCH_TRACE_MAX is %d.\n"+
			"Raise it deliberately if you mean to write that many full transcripts.",
			len(filter.IDs), max)
	}

	if inResultsTree(dir) && os.Getenv("SHMEM_BENCH_TRACE_ALLOW_RESULTS") != "1" {
		t.Fatalf("trace dir %s is inside benchmarks/results/.\n"+
			"That tree is committed -- .gitignore anchors /results/ at the repo root, so\n"+
			"benchmarks/results/ is deliberately NOT ignored -- and traces hold verbatim\n"+
			"prompts and answers. Use a directory outside it, or set\n"+
			"SHMEM_BENCH_TRACE_ALLOW_RESULTS=1 if you are certain.", dir)
	}
}

func traceMax(t *testing.T) int {
	t.Helper()
	raw := os.Getenv("SHMEM_BENCH_TRACE_MAX")
	if raw == "" {
		return defaultTraceMax
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		t.Fatalf("SHMEM_BENCH_TRACE_MAX=%q: want a positive integer", raw)
	}
	return n
}

// inResultsTree reports whether dir sits inside benchmarks/results/.
func inResultsTree(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	results, err := filepath.Abs("results")
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(results, abs)
	return err == nil && !strings.HasPrefix(rel, "..")
}

// newTraceContext builds the writer and the run description for one model.
//
// Called separately by each execution path rather than once and threaded,
// because the three paths are separate functions with fixed signatures and
// the only field that differs is the path's own name.
func newTraceContext(t *testing.T, model ModelEntry, cfg StudyConfig, execPath string) (*traceWriter, traceRun) {
	t.Helper()

	tw := newTraceWriter(t, model.Name, cfg.filter)
	run := traceRun{
		Corpus:           loadedCorpus,
		Model:            model.Name,
		ModelID:          model.Model,
		Provider:         model.Provider,
		JudgeModel:       judgeModel,
		ExecutionPath:    execPath,
		ArmMode:          armMode(),
		Chronological:    chronoMode(),
		ChatPrompt:       chatPromptMode(),
		NoTimeFilter:     noTimeFilterMode(),
		ConcisePrompt:    concisePromptMode(),
		BudgetMode:       budgetMode(),
		ScoreCombination: benchMemoryConfig().ScoreCombination,
		StartedAt:        time.Now().Format(time.RFC3339),
		PromptSet:        activePromptInfo(),
	}
	if cfg.filter != nil {
		run.FilterDigest = cfg.filter.Digest
	}
	if tw.enabled() {
		tw.writeRunManifest(t, run)
		t.Logf("Tracing %d questions to %s", len(cfg.filter.IDs), filepath.Join(tw.dir, tw.model))
	}
	return tw, run
}

// startTrace builds a trace for one question, or nil when tracing is off.
func startTrace(tw *traceWriter, run traceRun, item longMemEvalItem, budget int) *questionTrace {
	if !tw.enabled() {
		return nil
	}
	return newQuestionTrace(run, item, budget)
}
