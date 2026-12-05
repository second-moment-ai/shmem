package benchmarks

// Shared pieces of the three end-to-end ask harnesses (TestLongMemEvalStudy
// with SHMEM_TEST_STUDY_ASK=1, TestLoCoMoBenchmark with LOCOMO_ARM=ask,
// TestBEAM with BEAM_ARM=ask): the retrieval arm, a question-id filter,
// turn-keyed fact ids, and a token meter.
//
//	SHMEM_TEST_RETRIEVAL_ARM  baseline (default), narrow, narrow+session,
//	                          regex-remove, embed-router and the others
//	                          retrievalArmExperiment lists:
//	                          the qa.Experiment every Ask call gets (see
//	                          retrievalArmExperiment). baseline is a nil
//	                          Experiment, production retrieval exactly.
//	SHMEM_TEST_QUESTION_IDS   file of question ids to run, one per line, #
//	                          comments; the ids are the retrieval replay's
//	                          (LongMemEval question_id, LoCoMo
//	                          "c<conversation>-q<index>", BEAM
//	                          "<conversation_id>-q<index>"). Unset runs all.
//	SHMEM_TEST_USAGE_OUT      JSONL file; each run appends the input and
//	                          output tokens the Anthropic API reported, per
//	                          model. Unset meters nothing.
//	SHMEM_TEST_USAGE_CALLS    JSONL file; with SHMEM_TEST_USAGE_OUT set, each
//	                          Messages API response appends one line: the
//	                          run's label and retrieval arm, the time, the
//	                          model, the HTTP status, the
//	                          stop reason, the usage block and the wall time
//	                          of the request. A refused request (429, 5xx)
//	                          gets a line too, so retries can be counted.
//
// Stores are built with the replay's fact ids (assignTurnIDs): a stable id
// per turn, so two builds of a store are identical, ranking ties break the
// same way on every arm and every run, and a baseline answer's fact ids can
// be checked against the replay's (TestE2EBaselineMatchesReplay).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

const (
	retrievalArmEnv = "SHMEM_TEST_RETRIEVAL_ARM"
	questionIDsEnv  = "SHMEM_TEST_QUESTION_IDS"
	usageOutEnv     = "SHMEM_TEST_USAGE_OUT"
	usageCallsEnv   = "SHMEM_TEST_USAGE_CALLS"
)

// retrievalArmExperiment maps an arm name to the Experiment Ask gets.
//
//	baseline        nil: production retrieval.
//	narrow          the narrow relative-time table (qa.relTimePatternsNarrow:
//	                no window for "recently", "just now", "just" or
//	                "today"; "in the last week" is the last seven days).
//	narrow+session  narrow, plus the turns of the same session within one
//	                turn of each of the top 10 facts, placed behind them
//	                after the budget cut.
//	regex-remove    the reduced question-reading pattern lists
//	                (RegexSet "reduced"): the classifier and the temporal
//	                hint without the patterns judged too rigid or too loose.
//	embed-router    the embedding question router in place of the regex
//	                classifier (qa.Experiment.Classifier "embed"); it also
//	                sets Recall's temporal hint.
//	no-user-boost   user-written keyword hits scored like any other
//	                (qa.Experiment.UserBoost 1); the replay's
//	                REPLAY_USER_BOOST=1 and the asked replay's
//	                ASKED_USER_BOOST=1.
//	ablate-neutral  the four special rules whose removal alone changed
//	                nothing switched off together (ablateNeutral; the
//	                replay's REPLAY_ABLATE with that list).
//	hybrid          production retrieval with the embedding index on: nil
//	                Experiment, and retrievalArm refuses it unless
//	                SHMEM_EMBED_MODEL is set (the embedding index is a store
//	                setting, as in the replay, not an Experiment field).
//	replay-env      the Experiment the retrieval replay's switches select
//	                (replayExperiment: REPLAY_* and the SHMEM_EXP_*
//	                settings), so an answer run measures a replay's stack.
//	                requireRetrievalArm reads it once; nil when none is set.
func retrievalArmExperiment(name string) (*qa.Experiment, error) {
	switch name {
	case "", "baseline":
		return nil, nil
	case "narrow":
		return &qa.Experiment{TimeFilter: "narrow"}, nil
	case "narrow+session":
		return &qa.Experiment{TimeFilter: "narrow", Neighbours: "session", NeighbourTop: 10, NeighbourSpan: 1}, nil
	case "regex-remove":
		return &qa.Experiment{RegexSet: "reduced"}, nil
	case "extract-full-default":
		// Production retrieval and prompts; the default answer extraction
		// returns the whole reply instead of one line.
		return &qa.Experiment{Extract: qa.ExtractFullDefault}, nil
	case "no-anti-refusal":
		// As extract-full-default, with the anti-refusal clause removed
		// from the reader prompt.
		return &qa.Experiment{Extract: qa.ExtractFullDefault, NoAntiRefusal: true}, nil
	case "no-does-say":
		// As extract-full-default, without the instruction to state what
		// the context does say after an unsupported premise.
		return &qa.Experiment{Extract: qa.ExtractFullDefault, NoDoesSay: true}, nil
	case "model-prompt":
		// The reader model writes its own instructions; no extraction.
		return &qa.Experiment{PromptWriter: qa.PromptWriterReader, Extract: qa.ExtractOff}, nil
	case "regex-remove+prompts":
		// Reduced lists for retrieval only; the reader prompt and the
		// answer extraction keep the production question type.
		return &qa.Experiment{RegexSet: "reduced", KeepPrompts: true}, nil
	case "embed-router":
		return &qa.Experiment{Classifier: "embed"}, nil
	case "no-user-boost":
		return &qa.Experiment{UserBoost: 1}, nil
	case "ablate-neutral":
		e := &qa.Experiment{}
		if err := e.Ablate(ablateNeutral); err != nil {
			return nil, err
		}
		return e, nil
	case "hybrid":
		return nil, nil
	case "gold-type":
		// Every stage of Ask follows the benchmark's own question type
		// (qa.Experiment.ForceType, set per question by askProductionTyped).
		return &qa.Experiment{}, nil
	case "gold-prompt":
		// Retrieval follows the classifier as in production; the reader
		// prompt and the answer extraction follow the gold type.
		return &qa.Experiment{ForcePromptOnly: true}, nil
	case "replay-env":
		if !replayEnvRead {
			return nil, fmt.Errorf("%s=replay-env: the replay switches are read by requireRetrievalArm, which has not run", retrievalArmEnv)
		}
		return replayEnvExp, nil
	}
	return nil, fmt.Errorf("%s=%q: want baseline, narrow, narrow+session, regex-remove, regex-remove+prompts, extract-full-default, no-anti-refusal, no-does-say, model-prompt, embed-router, no-user-boost, ablate-neutral, hybrid, gold-type, gold-prompt or replay-env", retrievalArmEnv, name)
}

// ablateNeutral is the ablate-neutral arm's list (qa.Experiment.Ablate).
const ablateNeutral = "expansion,type-budgets,recency,time-filter"

// retrievalArm reads the arm from the environment. The older
// SHMEM_TEST_STUDY_NO_TIME_FILTER switch is the time filter "off" and only
// combines with the baseline arm.
func retrievalArm() (string, *qa.Experiment, error) {
	name := os.Getenv(retrievalArmEnv)
	if name == "" {
		name = "baseline"
	}
	exp, err := retrievalArmExperiment(name)
	if err != nil {
		return name, nil, err
	}
	if name == "hybrid" && os.Getenv("SHMEM_EMBED_MODEL") == "" {
		return name, nil, fmt.Errorf("%s=hybrid needs SHMEM_EMBED_MODEL (and its provider) set; without it the arm is the baseline", retrievalArmEnv)
	}
	if noTimeFilterMode() {
		if exp != nil {
			return name, nil, fmt.Errorf("SHMEM_TEST_STUDY_NO_TIME_FILTER and %s=%s both choose the time filter; set one", retrievalArmEnv, name)
		}
		return "no_time_filter", &qa.Experiment{TimeFilter: "off"}, nil
	}
	return name, exp, nil
}

// replayEnvExp is the replay-env arm's Experiment, read once by
// requireRetrievalArm.
var (
	replayEnvExp  *qa.Experiment
	replayEnvRead bool
)

// requireRetrievalArm fails the test on a bad arm and logs the arm.
func requireRetrievalArm(t *testing.T) string {
	t.Helper()
	if os.Getenv(retrievalArmEnv) == "replay-env" && !replayEnvRead {
		replayEnvExp, _ = replayExperiment(t)
		replayEnvRead = true
	}
	name, exp, err := retrievalArm()
	if err != nil {
		t.Fatal(err)
	}
	if exp == nil {
		t.Logf("Retrieval arm: %s (production retrieval, Experiment nil)", name)
	} else {
		data, _ := json.Marshal(exp)
		t.Logf("Retrieval arm: %s %s", name, data)
	}
	return name
}

// askRun is one question answered through qa.Pipeline.Ask on the selected
// arm.
type askRun struct {
	Res qa.Result
	// Answer and Raw are Res.Answer and Res.RawResponse without the notes
	// Ask appends for a trimmed context or a truncated answer, so the judge
	// sees the model's text only. Answer also drops the citation markers,
	// as the benchmarks' own answer paths do.
	Answer, Raw  string
	Prompt       string
	Budget       int
	TimeFiltered bool
	Arm          string
	// Classifier names what chose Res.QuestionType: "regex", or under the
	// embed-router arm "embed" ("embed-fallback-regex" without the model).
	Classifier string
}

// promptRecorder passes calls through to the reader and keeps the last
// prompt, so the record shows what Ask sent. It is a Completer, so Ask
// still sees whether the reader stopped at its output limit.
type promptRecorder struct {
	llm.LLM
	mu     sync.Mutex
	prompt string
}

func (r *promptRecorder) note(p string) {
	r.mu.Lock()
	r.prompt = p
	r.mu.Unlock()
}

func (r *promptRecorder) Generate(p string) (string, error) {
	r.note(p)
	return r.LLM.Generate(p)
}

func (r *promptRecorder) Complete(p string) (llm.Completion, error) {
	r.note(p)
	return llm.CompleteOrGenerate(r.LLM, p)
}

// stripAskNotes removes the trim note and the truncation note Ask appends.
func stripAskNotes(s string, res qa.Result) string {
	if n := res.TrimNote(); n != "" {
		s = strings.TrimSuffix(s, n)
	}
	if res.Truncated {
		if i := strings.LastIndex(s, "\n\n[answer truncated:"); i >= 0 {
			s = s[:i]
		}
	}
	return s
}

// askProduction answers question over memDB the way `shmem ask` does, with
// the question's "now", the per-type budget, and the arm's Experiment.
func askProduction(memDB *db.MemoryDB, reader llm.LLM, question string, now time.Time) (askRun, error) {
	return askProductionTyped(memDB, reader, question, now, "")
}

// askProductionTyped is askProduction with the question's gold type, which
// the gold-type and gold-prompt arms pass to Ask as Experiment.ForceType.
// Other arms ignore it.
func askProductionTyped(memDB *db.MemoryDB, reader llm.LLM, question string, now time.Time, gold qa.QuestionType) (askRun, error) {
	name, exp, err := retrievalArm()
	if err != nil {
		return askRun{}, err
	}
	if name == "gold-type" || name == "gold-prompt" {
		if gold == "" {
			return askRun{}, fmt.Errorf("%s=%s needs the question's gold type; only TestLongMemEvalStudy supplies it", retrievalArmEnv, name)
		}
		e := *exp
		e.ForceType = gold
		exp = &e
	}
	rec := &promptRecorder{LLM: reader}
	p, err := qa.NewPipeline(memDB, rec)
	if err != nil {
		return askRun{}, fmt.Errorf("pipeline: %w", err)
	}
	tr := &qa.AskTrace{}
	res, askErr := p.Ask(question, 0, nil, qa.AskOptions{Now: now, SkipTrimWarning: true, Trace: tr, Experiment: exp})
	out := askRun{
		Res:        res,
		Answer:     qa.StripCitations(stripAskNotes(res.Answer, res)),
		Raw:        stripAskNotes(res.RawResponse, res),
		Prompt:     rec.prompt,
		Budget:     tr.ResolvedBudget,
		Arm:        name,
		Classifier: "regex",
		TimeFiltered: len(tr.Recalls) > 0 && tr.Recalls[0].Label == "windowed" &&
			tr.FallbackReason == "",
	}
	if tr.Classifier != "" {
		out.Classifier = tr.Classifier
	}
	return out, askErr
}

// --- Question ids ---

// questionIDFilter is SHMEM_TEST_QUESTION_IDS: nil when unset.
type questionIDFilter struct {
	path string
	ids  map[string]bool
	mu   sync.Mutex
	seen map[string]bool
}

func loadQuestionIDs(t *testing.T) *questionIDFilter {
	t.Helper()
	path := os.Getenv(questionIDsEnv)
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("%s: %v", questionIDsEnv, err)
	}
	defer f.Close()
	q := &questionIDFilter{path: path, ids: map[string]bool{}, seen: map[string]bool{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if s := strings.TrimSpace(sc.Text()); s != "" && !strings.HasPrefix(s, "#") {
			q.ids[s] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("%s: %v", questionIDsEnv, err)
	}
	if len(q.ids) == 0 {
		t.Fatalf("%s=%s lists no ids", questionIDsEnv, path)
	}
	t.Logf("Question ids: %d listed in %s", len(q.ids), path)
	return q
}

// want reports whether id is selected (always, with no filter).
func (q *questionIDFilter) want(id string) bool {
	if q == nil {
		return true
	}
	if !q.ids[id] {
		return false
	}
	q.mu.Lock()
	q.seen[id] = true
	q.mu.Unlock()
	return true
}

// requireSomeSelected fails a run whose id list matched nothing in this
// benchmark, which is a wrong file rather than an empty result.
func (q *questionIDFilter) requireSomeSelected(t *testing.T) {
	t.Helper()
	if q == nil {
		return
	}
	q.mu.Lock()
	n := len(q.seen)
	q.mu.Unlock()
	if n == 0 {
		t.Fatalf("%s=%s: none of its %d ids is a question of this benchmark", questionIDsEnv, q.path, len(q.ids))
	}
	t.Logf("Question ids: %d of %d listed ids selected", n, len(q.ids))
}

// --- Fact ids ---

// assignTurnIDs gives every fact the replay's stable id for its turn:
// replayFactID(bench, scope, turn key), with a repeated turn key (a
// LongMemEval haystack that lists one session twice) numbered "#1", "#2"
// in order. It returns fact id -> turn key, the set of turn keys, and how
// many facts repeated a key.
func assignTurnIDs(bench, scope string, facts []types.Fact, turnKey func(types.Fact) string) (map[string]string, map[string]bool, int) {
	turnOf, turns := map[string]string{}, map[string]bool{}
	seen := map[string]int{}
	duplicates := 0
	for i := range facts {
		key := turnKey(facts[i])
		idKey := key
		if n := seen[key]; n > 0 {
			idKey = fmt.Sprintf("%s#%d", key, n)
			duplicates++
		}
		seen[key]++
		facts[i].ID = replayFactID(bench, scope, idKey)
		turns[key] = true
		turnOf[string(facts[i].ID)] = key
	}
	return turnOf, turns, duplicates
}

// The turn keys of each benchmark, as the replay records them.
func lmeTurnKey(f types.Fact) string { return f.Metadata["session_id"] + ":" + f.Metadata["turn_idx"] }

func locomoTurnKey(f types.Fact) string { return normalizeLocomoDiaID(f.Metadata["dia_id"]) }

func beamTurnKey(f types.Fact) string { return f.Metadata["chat_id"] }

// --- Token meter ---

// usageTotals is what the API reported for one model.
type usageTotals struct {
	Calls            int64 `json:"calls"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
}

// usageMeter wraps http.DefaultTransport and adds up the usage block of
// every successful Messages API response, and of every OpenAI-compatible
// chat completion (chatUsage), by the model that answered.
type usageMeter struct {
	base  http.RoundTripper
	label string
	calls string // SHMEM_TEST_USAGE_CALLS, "" for no per-call log
	mu    sync.Mutex
	by    map[string]*usageTotals
}

// usageCall is one line of SHMEM_TEST_USAGE_CALLS.
type usageCall struct {
	Label      string `json:"label"`
	Arm        string `json:"retrieval_arm,omitempty"`
	At         string `json:"at"`
	Model      string `json:"model,omitempty"`
	Status     int    `json:"status"`
	StopReason string `json:"stop_reason,omitempty"`
	RetryAfter string `json:"retry_after,omitempty"`
	Error      string `json:"error,omitempty"`
	Millis     int64  `json:"ms"`
	usageBlock
}

type usageBlock struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_input_tokens"`
}

var usageCallsMu sync.Mutex

func (m *usageMeter) logCall(c usageCall) {
	if m.calls == "" {
		return
	}
	c.Arm, _, _ = retrievalArm()
	c.At = time.Now().UTC().Format(time.RFC3339)
	data, _ := json.Marshal(c)
	usageCallsMu.Lock()
	defer usageCallsMu.Unlock()
	f, err := os.OpenFile(m.calls, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", usageCallsEnv, err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\n", data)
}

func (m *usageMeter) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := m.base.RoundTrip(req)
	chat := strings.HasSuffix(req.URL.Path, "/chat/completions")
	if req.URL.Path != "/v1/messages" && !chat {
		return resp, err
	}
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
		c := usageCall{Label: m.label, Millis: time.Since(start).Milliseconds()}
		if err != nil {
			c.Error = "transport error"
		}
		if resp != nil {
			c.Status = resp.StatusCode
			c.RetryAfter = resp.Header.Get("Retry-After")
		}
		m.logCall(c)
		return resp, err
	}
	body, rerr := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if rerr != nil {
		m.logCall(usageCall{Label: m.label, Status: resp.StatusCode, Error: "body read error", Millis: time.Since(start).Milliseconds()})
		return resp, rerr
	}
	var msg struct {
		Model      string     `json:"model"`
		StopReason string     `json:"stop_reason"`
		Usage      usageBlock `json:"usage"`
	}
	ok := json.Unmarshal(body, &msg) == nil && msg.Model != ""
	if chat {
		msg.Model, msg.StopReason, msg.Usage, ok = chatUsage(body)
	}
	if ok {
		m.logCall(usageCall{Label: m.label, Model: msg.Model, Status: resp.StatusCode, StopReason: msg.StopReason,
			Millis: time.Since(start).Milliseconds(), usageBlock: msg.Usage})
		m.mu.Lock()
		u := m.by[msg.Model]
		if u == nil {
			u = &usageTotals{}
			m.by[msg.Model] = u
		}
		u.Calls++
		u.InputTokens += msg.Usage.InputTokens
		u.OutputTokens += msg.Usage.OutputTokens
		u.CacheReadTokens += msg.Usage.CacheReadTokens
		u.CacheWriteTokens += msg.Usage.CacheWriteTokens
		m.mu.Unlock()
	}
	return resp, nil
}

// chatUsage reads the model, the stop reason and the usage block of an
// OpenAI-compatible chat completion (OpenRouter and the like) in the
// Messages API's terms: prompt tokens are input (cached ones counted as
// cache reads, the rest as input), completion tokens are output, and a
// "length" finish is a max_tokens stop.
func chatUsage(body []byte) (model, stop string, u usageBlock, ok bool) {
	var r struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &r) != nil || r.Model == "" {
		return "", "", usageBlock{}, false
	}
	if len(r.Choices) > 0 {
		stop = r.Choices[0].FinishReason
		if stop == "length" {
			stop = "max_tokens"
		}
	}
	cached := min(r.Usage.PromptTokensDetails.CachedTokens, r.Usage.PromptTokens)
	u = usageBlock{InputTokens: r.Usage.PromptTokens - cached, CacheReadTokens: cached, OutputTokens: r.Usage.CompletionTokens}
	return r.Model, stop, u, true
}

// installUsageMeter meters the run when SHMEM_TEST_USAGE_OUT is set. Call
// it before any LLM client is made: the Anthropic client takes its
// transport when it is built. It returns a function that appends the run's
// totals, with label and the number of questions answered, to the file.
func installUsageMeter(t *testing.T, label string) func(questions int) {
	t.Helper()
	path := os.Getenv(usageOutEnv)
	if path == "" {
		return func(int) {}
	}
	m := &usageMeter{base: http.DefaultTransport, label: label, calls: os.Getenv(usageCallsEnv), by: map[string]*usageTotals{}}
	http.DefaultTransport = m
	t.Cleanup(func() { http.DefaultTransport = m.base })
	started := time.Now().UTC()
	return func(questions int) {
		m.mu.Lock()
		models := make([]string, 0, len(m.by))
		for k := range m.by {
			models = append(models, k)
		}
		sort.Strings(models)
		by := make(map[string]usageTotals, len(m.by))
		for _, k := range models {
			by[k] = *m.by[k]
		}
		m.mu.Unlock()
		arm, _, _ := retrievalArm()
		rec := map[string]any{
			"label":         label,
			"retrieval_arm": arm,
			"started":       started.Format(time.RFC3339),
			"finished":      time.Now().UTC().Format(time.RFC3339),
			"questions":     questions,
			"by_model":      by,
		}
		data, _ := json.Marshal(rec)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Errorf("%s: %v", usageOutEnv, err)
			return
		}
		defer f.Close()
		fmt.Fprintf(f, "%s\n", data)
		for _, k := range models {
			u := by[k]
			t.Logf("Usage %s: %d calls, %d input, %d output, %d cache read, %d cache write tokens",
				k, u.Calls, u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
		}
	}
}

// --- Tests ---

func TestRetrievalArmExperiment(t *testing.T) {
	for _, c := range []struct {
		name string
		want *qa.Experiment
	}{
		{"", nil},
		{"baseline", nil},
		{"narrow", &qa.Experiment{TimeFilter: "narrow"}},
		{"narrow+session", &qa.Experiment{TimeFilter: "narrow", Neighbours: "session", NeighbourTop: 10, NeighbourSpan: 1}},
		{"regex-remove", &qa.Experiment{RegexSet: "reduced"}},
		{"embed-router", &qa.Experiment{Classifier: "embed"}},
		{"no-user-boost", &qa.Experiment{UserBoost: 1}},
		{"hybrid", nil},
	} {
		got, err := retrievalArmExperiment(c.name)
		if err != nil {
			t.Fatalf("%q: %v", c.name, err)
		}
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(c.want)
		if string(gj) != string(wj) {
			t.Errorf("%q = %s, want %s", c.name, gj, wj)
		}
	}
	if _, err := retrievalArmExperiment("session"); err == nil {
		t.Error("unknown arm accepted")
	}
	t.Setenv(retrievalArmEnv, "narrow")
	t.Setenv("SHMEM_TEST_STUDY_NO_TIME_FILTER", "1")
	if _, _, err := retrievalArm(); err == nil {
		t.Error("narrow with NO_TIME_FILTER accepted")
	}
}

// TestRetrievalArmMatchesReplaySwitches checks that the answer-test arms
// select, in the end-to-end harnesses, the Experiment the retrieval replay's
// REPLAY_* switches select (replayExperiment), so an end-to-end score and a
// replay's evidence recall describe the same retrieval.
func TestRetrievalArmMatchesReplaySwitches(t *testing.T) {
	for _, c := range []struct {
		arm string
		env map[string]string
	}{
		{"baseline", nil},
		{"no-user-boost", map[string]string{"REPLAY_USER_BOOST": "1"}},
		{"ablate-neutral", map[string]string{"REPLAY_ABLATE": ablateNeutral}},
		{"hybrid", nil}, // the embedding index is SHMEM_EMBED_MODEL in both
	} {
		t.Run(c.arm, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			want, _ := replayExperiment(t)
			got, err := retrievalArmExperiment(c.arm)
			if err != nil {
				t.Fatal(err)
			}
			gj, _ := json.Marshal(got)
			wj, _ := json.Marshal(want)
			if string(gj) != string(wj) {
				t.Errorf("arm %s = %s, replay switches give %s", c.arm, gj, wj)
			}
		})
	}
	t.Setenv(retrievalArmEnv, "hybrid")
	t.Setenv("SHMEM_EMBED_MODEL", "")
	if _, _, err := retrievalArm(); err == nil {
		t.Error("hybrid accepted without SHMEM_EMBED_MODEL")
	}
}

func TestStripAskNotes(t *testing.T) {
	res := qa.Result{FactsConsulted: 3, FactsDropped: 2}
	note := res.TrimNote()
	if got := stripAskNotes("Paris"+note, res); got != "Paris" {
		t.Errorf("trim note not stripped: %q", got)
	}
	res = qa.Result{Truncated: true}
	if got := stripAskNotes("Par\n\n[answer truncated: reached the 4096-token output limit.]", res); got != "Par" {
		t.Errorf("truncation note not stripped: %q", got)
	}
	if got := stripAskNotes("Paris", qa.Result{}); got != "Paris" {
		t.Errorf("clean answer changed: %q", got)
	}
}

func TestQuestionIDFilter(t *testing.T) {
	path := t.TempDir() + "/ids.txt"
	if err := os.WriteFile(path, []byte("# arm 2\nc0-q1\n\nc3-q7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(questionIDsEnv, path)
	q := loadQuestionIDs(t)
	if !q.want("c0-q1") || q.want("c0-q2") || !q.want("c3-q7") {
		t.Errorf("filter: %+v", q.ids)
	}
	var none *questionIDFilter
	if !none.want("anything") {
		t.Error("nil filter refused an id")
	}
}

// TestE2EAskMatchesReplay checks, without a model, that the end-to-end
// harnesses retrieve exactly what the retrieval replay does: for each
// selected question and each retrieval arm, the facts Ask hands the reader
// over the harness's store (askProduction) equal those over the replay's
// store (buildReplayStore, replayAskOptions with the same Experiment).
//
//	SHMEM_TEST_E2E_CHECK=1 [SHMEM_TEST_QUESTION_IDS=ids.txt] \
//	  [LONGMEMEVAL_PATH=...] LOCOMO_PATH=locomo10.json BEAM_PATH=<dir with 100K.jsonl> \
//	  go test -tags sqlite_fts5 -run '^TestE2EAskMatchesReplay$' -v -timeout 0 ./benchmarks/
//
// Without SHMEM_TEST_QUESTION_IDS it checks the first three questions of
// each benchmark. A benchmark whose dataset variable is unset is skipped.
func TestE2EAskMatchesReplay(t *testing.T) {
	if os.Getenv("SHMEM_TEST_E2E_CHECK") != "1" {
		t.Skip("set SHMEM_TEST_E2E_CHECK=1 to compare the ask harnesses' retrieval with the replay's")
	}
	ids := loadQuestionIDs(t)
	arms := []string{"baseline", "narrow", "narrow+session", "regex-remove", "embed-router", "no-user-boost", "ablate-neutral"}
	if os.Getenv("SHMEM_EMBED_MODEL") != "" {
		arms = append(arms, "hybrid")
	}
	pick := func() func(string) bool {
		n := 0
		return func(id string) bool {
			if ids != nil {
				return ids.want(id)
			}
			n++
			return n <= 3
		}
	}
	reader := replayReader{llm.NewMockLLM()}
	checked, differs := 0, map[string]int{}
	compare := func(bench, id, question string, now time.Time, harness *db.MemoryDB, replay *replayStore) {
		t.Helper()
		var base []string
		for _, arm := range arms {
			t.Setenv(retrievalArmEnv, arm)
			a, err := askProduction(harness, reader, question, now)
			if err != nil {
				t.Errorf("%s %s %s: harness ask: %v", bench, id, arm, err)
				continue
			}
			exp, _ := retrievalArmExperiment(arm)
			p, err := qa.NewPipeline(replay.db, reader)
			if err != nil {
				t.Fatal(err)
			}
			want, err := p.Ask(question, 0, nil, replayAskOptions(now, "off", exp))
			if err != nil {
				t.Errorf("%s %s %s: replay ask: %v", bench, id, arm, err)
				continue
			}
			if a.Res.QuestionType != want.QuestionType {
				t.Errorf("%s %s %s: harness typed %s, replay %s", bench, id, arm, a.Res.QuestionType, want.QuestionType)
			}
			if strings.Join(a.Res.FactIDs, ",") != strings.Join(want.FactIDs, ",") {
				t.Errorf("%s %s %s: harness and replay retrieved different facts (%d vs %d)",
					bench, id, arm, len(a.Res.FactIDs), len(want.FactIDs))
			}
			if arm == "baseline" {
				base = a.Res.FactIDs
			} else if strings.Join(a.Res.FactIDs, ",") != strings.Join(base, ",") {
				differs[arm]++
			}
		}
		t.Setenv(retrievalArmEnv, "")
		checked++
	}

	// LongMemEval: one store per question.
	if os.Getenv("LONGMEMEVAL_PATH") != "" {
		want := pick()
		for _, item := range loadLongMemEval(t) {
			if !want(item.QuestionID) {
				continue
			}
			harness, _, _ := buildDBForItem(t, item, t.TempDir())
			replay := buildReplayStore(t, "lme", item.QuestionID, allFactsForItem(item), lmeTurnKey)
			compare("lme", item.QuestionID, item.Question, parseLMEDate(item.QuestionDate), harness, replay)
			harness.Close()
			replay.close()
		}
	}

	// LoCoMo: one store per conversation.
	if path := os.Getenv("LOCOMO_PATH"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var dataset locomoDataset
		if err := json.Unmarshal(data, &dataset); err != nil {
			t.Fatal(err)
		}
		want := pick()
		for ci, conv := range dataset {
			var qis []int
			for qi := range conv.QA {
				if want(fmt.Sprintf("c%d-q%d", ci, qi)) {
					qis = append(qis, qi)
				}
			}
			if len(qis) == 0 {
				continue
			}
			facts := locomoStoreFacts(conv.Conversation, ci, locomoProject())
			harness, err := db.NewMemoryDB(t.TempDir(), llm.NewMockLLM(), benchMemoryConfig())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := harness.InsertBatch(facts); err != nil {
				t.Fatal(err)
			}
			var latest time.Time
			for _, f := range facts {
				if f.Timestamp.After(latest) {
					latest = f.Timestamp
				}
			}
			rfacts := loadLocomoFacts(conv.Conversation, ci, "")
			setLocomoSessionIDs(rfacts, ci)
			replay := buildReplayStore(t, "locomo", fmt.Sprintf("c%d", ci), rfacts, locomoTurnKey)
			for _, qi := range qis {
				compare("locomo", fmt.Sprintf("c%d-q%d", ci, qi), conv.QA[qi].Question, latest, harness, replay)
			}
			harness.Close()
			replay.close()
		}
	}

	// BEAM 100K: one store per conversation.
	if path := os.Getenv("BEAM_PATH"); path != "" {
		convs, _ := loadBEAM(t, path, "100K")
		want := pick()
		for _, conv := range convs {
			var qis []int
			for qi := range conv.Questions {
				if want(fmt.Sprintf("%s-q%d", conv.ConversationID, qi)) {
					qis = append(qis, qi)
				}
			}
			if len(qis) == 0 {
				continue
			}
			facts, _ := beamStoreFacts(conv, beamEnv("BEAM_PROJECT", "beam"))
			dir, _, err := beamStore(t, conv, facts, "")
			if err != nil {
				t.Fatal(err)
			}
			harness, err := db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
			if err != nil {
				t.Fatal(err)
			}
			rfacts, _, _ := beamFacts(conv, "beam")
			replay := buildReplayStore(t, "beam", conv.ConversationID, rfacts, beamTurnKey)
			now := beamLastAnchor(conv)
			for _, qi := range qis {
				compare("beam", fmt.Sprintf("%s-q%d", conv.ConversationID, qi), conv.Questions[qi].Question, now, harness, replay)
			}
			harness.Close()
			replay.close()
		}
	}

	if checked == 0 {
		t.Fatal("no question checked; set LONGMEMEVAL_PATH, LOCOMO_PATH or BEAM_PATH")
	}
	t.Logf("checked %d questions x %d arms; retrieval differs from baseline: narrow %d, narrow+session %d, regex-remove %d, embed-router %d, no-user-boost %d, ablate-neutral %d",
		checked, len(arms), differs["narrow"], differs["narrow+session"], differs["regex-remove"], differs["embed-router"], differs["no-user-boost"], differs["ablate-neutral"])
}
