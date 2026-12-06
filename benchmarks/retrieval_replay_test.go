package benchmarks

// No-model retrieval replay: which gold evidence turns reach the reader.
//
// For every benchmark question this loads the conversation into a shmem
// store, one fact per turn, and runs qa.Pipeline.Ask with a reader that
// returns a fixed string, so no model is called. That exercises the whole
// retrieval half of Ask as shipped: question-type regex, per-type fact
// budget, time filter, downweighting, the keep-filter and the context-budget
// trim. Each question becomes one JSON line saying which of its gold
// evidence turns are among the facts the reader would have seen
// (Result.FactIDs).
//
//	REPLAY_BENCH=lme|locomo|beam [REPLAY_OUTPUT=out.jsonl] [REPLAY_LIMIT=N] [REPLAY_IDS=ids.txt] \
//	  [LONGMEMEVAL_PATH=...] [LOCOMO_PATH=...] [BEAM_PATH=...] [SHMEM_QA_MAX_FACTS=N] \
//	  go test -tags sqlite_fts5 -run '^TestRetrievalReplay$' -v -timeout 0 ./benchmarks/
//
// Environment:
//
//	REPLAY_BENCH      lme, locomo or beam. Unset skips the test.
//	REPLAY_OUTPUT     JSONL output path. Default: replay-<bench>.jsonl in the
//	                  OS temp dir. Never point it at a committed path.
//	REPLAY_LIMIT      keep only the first N questions (after REPLAY_IDS).
//	REPLAY_IDS        file of question ids to keep, one per line, # comments.
//	LONGMEMEVAL_PATH  LongMemEval corpus; default the first of
//	                  corpusCandidates found (longmemeval_s_cleaned first).
//	LOCOMO_PATH       locomo10.json (required for locomo).
//	BEAM_PATH         one BEAM bucket file exported by scripts/export-beam.py
//	                  with evidence labels (required for beam).
//	REPLAY_TRACE      off, summary (default) or full: how much of Ask's
//	                  retrieval trace each record carries; see
//	                  retrieval_replay_trace_test.go.
//
// Experimental retrieval arms (qa.Experiment; all unset = production):
//
//	REPLAY_TIME_FILTER       default, narrow or off: the relative-time
//	                         pattern table (see qa.relTimePatternsNarrow).
//	REPLAY_WINDOW_MIN_FACTS  N > 0: backfill a windowed recall that kept
//	                         fewer than N facts from the unfiltered ranking.
//	REPLAY_NEIGHBOURS        time or session: add the turns around the top
//	                         facts after the budget cut.
//	REPLAY_NEIGHBOUR_TOP     anchors (default 10).
//	REPLAY_NEIGHBOUR_SPAN    turns before and after each anchor (default 1).
//	REPLAY_CANDIDATE_LIMIT   N > 0: per-index candidate limit on the capped
//	                         path in place of max(2*budget, 400).
//	REPLAY_WEIGHTED_POOL     1: cut each index's candidate pool by its score
//	                         times the question type's down-weights, not by
//	                         its score alone.
//	REPLAY_TOOL_FACTOR       factor in (0, 1] in place of the 0.25 down-weight
//	                         of tool output (qa.Experiment.ToolFactor).
//	REPLAY_FACT_CAP          token count > 0 that caps one fact's share of the
//	                         context in place of half the context budget
//	                         (qa.Experiment.FactTokenCap).
//	REPLAY_NO_RECENCY        1: no recency (newest-fact) candidates.
//	REPLAY_CAPPED_PATH       1: take the capped path on every store (as if
//	                         the full-scan threshold were 0).
//	REPLAY_DROP_TIME_WORDS   1: drop time-phrase words from the keyword query.
//	REPLAY_DROP_COMMON       fraction in (0, 1): drop keyword tokens matching
//	                         more than this fraction of the store's facts.
//	REPLAY_NO_USER_BOOST     1: no user boost on keyword hits.
//	REPLAY_USER_BOOST        factor > 0 in place of the keyword index's
//	                         user boost of 2 (qa.Experiment.UserBoost).
//	REPLAY_USER_BOOST_TYPES  comma-separated question types that keep the
//	                         user boost; every other routed type gets none
//	                         (qa.Experiment.UserBoostTypes).
//	REPLAY_USER_BOOST_NO_TOOL_STORE  1: keep the user boost only while the
//	                         store holds no tool-output facts
//	                         (qa.Experiment.UserBoostNoToolStore). Benchmark
//	                         stores hold user and assistant turns only, so
//	                         the boost stays on; records carry
//	                         store_has_tool (needs a trace).
//	REPLAY_USER_BOOST_PROVENANCE  person or agent-message: boost only user
//	                         turns of that origin, and not facts that merely
//	                         carry "[user]" (qa.Experiment.UserBoostProvenance).
//	REPLAY_USER_BOOST_ORACLE half or any: an answer-key upper bound, not a
//	                         setting. A question keeps the production user
//	                         boost when its gold turns are user turns (source
//	                         user) - for half when at least half of them are,
//	                         for any when at least one is - and runs as under
//	                         REPLAY_NO_USER_BOOST otherwise. Records carry
//	                         oracle_boost and evidence_user_turns. Not
//	                         combinable with REPLAY_NO_USER_BOOST or
//	                         REPLAY_USER_BOOST.
//	REPLAY_REGEX_SET         reduced: the reduced question-reading pattern
//	                         lists (classifier and temporal hint; the
//	                         end-to-end arm regex-remove).
//	REPLAY_FUSION            rrf: reciprocal rank fusion of the index
//	                         rankings even without an embedding index.
//	REPLAY_CLASSIFIER        embed: the embedding question router in place
//	                         of the regex classifier (the e2e harness's
//	                         embed-router arm). Its model is read from the
//	                         go-potion cache (GO_POTION_HOME); records then
//	                         carry "classifier" and "embed_classify".
//	REPLAY_SCOPE_IN_INDEX    1: put every fact of a store in one project
//	                         (replayScopeProject) and apply that project as
//	                         the scope inside retrieval
//	                         (qa.Experiment.ScopeInIndex). A store holds one
//	                         project, so this should change nothing; it
//	                         checks that the scoped search paths rank as
//	                         the unscoped ones do.
//	REPLAY_FUSION_WEIGHTS    lists or fused: keep the user boost and the
//	                         down-weighting under rank fusion
//	                         (qa.Experiment.FusionWeights).
//	REPLAY_RECENCY           lift-1d, lift-7d, expand, expand-topic,
//	                         expand-partial, expand-topic-partial or topic:
//	                         favour newer facts (qa.Experiment.Recency,
//	                         "lift" with a half-life of one or seven days,
//	                         or the form of that name; "topic" is the
//	                         no-recency control).
//	REPLAY_RECENCY_GATE      all (default) or detector: every question, or
//	                         the ones qa.DetectRecentWork flags
//	                         (qa.Experiment.RecencyDetect). Records carry
//	                         recent_work (the detector's reading) whenever
//	                         REPLAY_RECENCY is set.
//	REPLAY_ABLATE            comma-separated rules to switch off
//	                         (qa.Experiment.Ablate: tool-demotion,
//	                         echo-demotion, expansion, floor-pad,
//	                         type-budgets, recency, time-filter, full-scan).
//
//	REPLAY_RERANK_DUMP       a file path: under SHMEM_EXP_RERANK, append each
//	                         question's rescored candidates (features, and
//	                         each fact's turn key) as one JSON line.
//	REPLAY_RERANK_EXTERNAL   a JSON file mapping question ids to fact scores
//	                         (qa.Rerank.External), for an outside grader.
//
// Every record carries the settings in "arm", with SHMEM_QA_MAX_FACTS.
//	SHMEM_QA_MAX_FACTS, SHMEM_QA_DOWNWEIGHT, SHMEM_BENCH_FUSION,
//	SHMEM_BENCH_NO_TEMPORAL and SHMEM_EMBED_MODEL pass through as in the
//	other harnesses. Leave SHMEM_EMBED_MODEL unset for a no-model run.
//
// Question ids: LongMemEval question_id; LoCoMo "c<conversation index>-q<index
// into its qa list>"; BEAM "<conversation_id>-q<index into its questions>".
//
// Turn keys: LongMemEval "<session_id>:<turn_idx>" (gold = has_answer
// turns); LoCoMo the dia_id, normalised to "D<session>:<turn>" (gold = the
// question's evidence); BEAM the turn's chat id (gold =
// source_chat_ids_flat).
//
// Stores: one per question on LongMemEval, one per conversation on LoCoMo
// and BEAM. Fact ids are name-based UUIDs of (benchmark, conversation or
// question, turn key), so two builds of a store are identical and ranking
// ties, which break by fact id, break the same way on every run.
//
// "now": LongMemEval the question_date; LoCoMo the latest fact timestamp in
// the conversation; BEAM the latest batch anchor plus one day, as the BEAM
// harness asks.
//
// Scored set: every question with at least one resolvable gold turn, less
// LongMemEval and BEAM abstention questions and LoCoMo category 5
// (adversarial). Excluded questions are still replayed and emitted, with
// scored=false and the reason in flags.excluded.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// replayRecord is one question's replay.
type replayRecord struct {
	Benchmark      string `json:"benchmark"`
	QuestionID     string `json:"question_id"`
	ConversationID string `json:"conversation_id,omitempty"`
	Question       string `json:"question"`
	// QuestionType is the benchmark's own type or category name.
	QuestionType string `json:"question_type"`
	Now          string `json:"now"`

	// RegexType is Ask's classification (Result.QuestionType), whichever
	// classifier made it.
	RegexType string `json:"regex_type"`
	// Classifier and EmbedClassify are set under REPLAY_CLASSIFIER=embed
	// (qa.AskTrace.Classifier and EmbedClassify; they need a trace, so
	// they are absent under REPLAY_TRACE=off).
	Classifier     string                 `json:"classifier,omitempty"`
	EmbedClassify  *qa.EmbedClassifyTrace `json:"embed_classify,omitempty"`
	FactsConsulted int                    `json:"facts_consulted"`
	FactsDropped   int                    `json:"facts_dropped"`
	FactsExcerpted int                    `json:"facts_excerpted"`
	// StoreHasTool is set under REPLAY_USER_BOOST_NO_TOOL_STORE: whether
	// the last recall found tool-output facts (and so dropped the boost).
	StoreHasTool *bool `json:"store_has_tool,omitempty"`
	// OracleBoost and EvidenceUserTurns are set under
	// REPLAY_USER_BOOST_ORACLE: whether the question kept the user boost,
	// and how many of its gold turns are user turns.
	OracleBoost       *bool `json:"oracle_boost,omitempty"`
	EvidenceUserTurns *int  `json:"evidence_user_turns,omitempty"`
	// RecentWork is qa.DetectRecentWork's reading of the question, set
	// under REPLAY_RECENCY.
	RecentWork *bool `json:"recent_work,omitempty"`
	// FactIDs and ReturnedTurns are the facts that reach the reader, in
	// prompt order.
	FactIDs       []string `json:"fact_ids"`
	ReturnedTurns []string `json:"returned_turns"`

	EvidenceTurns []string `json:"evidence_turns"`
	// EvidenceSessions is LongMemEval's answer_session_ids.
	EvidenceSessions []string `json:"evidence_sessions,omitempty"`
	// EvidenceRoles is BEAM's structured label (role -> chat ids, or a
	// list of mentions), as exported.
	EvidenceRoles     json.RawMessage `json:"evidence_roles,omitempty"`
	RetrievedEvidence []string        `json:"retrieved_evidence"`
	Scored            bool            `json:"scored"`

	StoreFacts   int         `json:"store_facts"`
	RetrievalMs  float64     `json:"retrieval_ms"`
	StoreBuildMs float64     `json:"store_build_ms"`
	Error        string      `json:"error,omitempty"`
	Flags        replayFlags `json:"flags"`

	// The trace summary (REPLAY_TRACE=summary or full), inlined; nil under
	// REPLAY_TRACE=off. See retrieval_replay_trace_test.go.
	*replayTraceSummary

	// Trace is the whole qa.AskTrace under REPLAY_TRACE=full.
	Trace *qa.AskTrace `json:"trace,omitempty"`

	// Arm is the run's retrieval settings.
	Arm replayArm `json:"arm"`
}

// replayArm is a run's retrieval settings: the experiment arms (defaults
// spelled out) and the raw SHMEM_QA_MAX_FACTS ("" when unset).
type replayArm struct {
	TimeFilter     string `json:"time_filter"`
	WindowMinFacts int    `json:"window_min_facts"`
	Neighbours     string `json:"neighbours"`
	NeighbourTop   int    `json:"neighbour_top"`
	NeighbourSpan  int    `json:"neighbour_span"`
	MaxFacts       string `json:"max_facts"`

	CandidateLimit     int     `json:"candidate_limit,omitempty"`
	WeightedPool       bool    `json:"weighted_pool,omitempty"`
	ToolFactor         float64 `json:"tool_factor,omitempty"`
	FactTokenCap       int     `json:"fact_token_cap,omitempty"`
	NoRecency          bool    `json:"no_recency,omitempty"`
	CappedPath         bool    `json:"capped_path,omitempty"`
	DropTimeWords      bool    `json:"drop_time_words,omitempty"`
	DropCommonFraction float64 `json:"drop_common_fraction,omitempty"`
	NoUserBoost        bool    `json:"no_user_boost,omitempty"`
	UserBoost          float64 `json:"user_boost,omitempty"`
	UserBoostTypes     string  `json:"user_boost_types,omitempty"`
	UserBoostNoTool    bool    `json:"user_boost_no_tool_store,omitempty"`
	UserBoostProv      string  `json:"user_boost_provenance,omitempty"`
	UserBoostOracle    string  `json:"user_boost_oracle,omitempty"`
	Fusion             string  `json:"fusion,omitempty"`
	RegexSet           string  `json:"regex_set,omitempty"`
	Classifier         string  `json:"classifier,omitempty"`
	ScopeInIndex       bool    `json:"scope_in_index,omitempty"`
	FusionWeights      string  `json:"fusion_weights,omitempty"`
	Ablate             string  `json:"ablate,omitempty"`
	Recency            string  `json:"recency,omitempty"`
	RecencyGate        string  `json:"recency_gate,omitempty"`
	LocationPrior      float64 `json:"location_prior,omitempty"`
	BranchPriorOnly    bool    `json:"branch_prior_only,omitempty"`
}

// replayScopeProject is the one project every fact joins under
// REPLAY_SCOPE_IN_INDEX.
const replayScopeProject = "replay"

// replayExperiment reads the REPLAY_* arm variables. It returns a nil
// Experiment when none is set, so a default run takes Ask's production
// path untouched.
func replayExperiment(t *testing.T) (*qa.Experiment, replayArm) {
	t.Helper()
	arm := replayArm{TimeFilter: "default", Neighbours: "none", MaxFacts: os.Getenv("SHMEM_QA_MAX_FACTS")}
	var e qa.Experiment
	set := false
	if v := os.Getenv("REPLAY_TIME_FILTER"); v != "" {
		switch v {
		case "default", "narrow", "legacy", "off":
		default:
			t.Fatalf("REPLAY_TIME_FILTER=%q: want default, narrow or off", v)
		}
		e.TimeFilter, arm.TimeFilter, set = v, v, true
	}
	atoi := func(name string) int {
		v := os.Getenv(name)
		if v == "" {
			return 0
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			t.Fatalf("%s=%q is not a non-negative integer", name, v)
		}
		set = true
		return n
	}
	e.WindowMinFacts = atoi("REPLAY_WINDOW_MIN_FACTS")
	arm.WindowMinFacts = e.WindowMinFacts
	if v := os.Getenv("REPLAY_NEIGHBOURS"); v != "" {
		switch v {
		case "time", "session":
		default:
			t.Fatalf("REPLAY_NEIGHBOURS=%q: want time or session", v)
		}
		e.Neighbours, arm.Neighbours, set = v, v, true
	}
	e.NeighbourTop = atoi("REPLAY_NEIGHBOUR_TOP")
	e.NeighbourSpan = atoi("REPLAY_NEIGHBOUR_SPAN")
	if e.Neighbours != "" {
		arm.NeighbourTop, arm.NeighbourSpan = 10, 1
		if e.NeighbourTop > 0 {
			arm.NeighbourTop = e.NeighbourTop
		}
		if e.NeighbourSpan > 0 {
			arm.NeighbourSpan = e.NeighbourSpan
		}
	}
	e.CandidateLimit = atoi("REPLAY_CANDIDATE_LIMIT")
	arm.CandidateLimit = e.CandidateLimit
	flag := func(name string) bool {
		switch v := os.Getenv(name); v {
		case "":
			return false
		case "1":
			set = true
			return true
		default:
			t.Fatalf("%s=%q: want 1 or unset", name, v)
			return false
		}
	}
	e.NoRecency = flag("REPLAY_NO_RECENCY")
	e.CappedPath = flag("REPLAY_CAPPED_PATH")
	e.DropTimeWords = flag("REPLAY_DROP_TIME_WORDS")
	e.NoUserBoost = flag("REPLAY_NO_USER_BOOST")
	e.WeightedPool = flag("REPLAY_WEIGHTED_POOL")
	arm.WeightedPool = e.WeightedPool
	arm.NoRecency, arm.CappedPath, arm.DropTimeWords, arm.NoUserBoost = e.NoRecency, e.CappedPath, e.DropTimeWords, e.NoUserBoost
	if v := os.Getenv("REPLAY_TOOL_FACTOR"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f > 1 {
			t.Fatalf("REPLAY_TOOL_FACTOR=%q: want a factor in (0, 1]", v)
		}
		e.ToolFactor, arm.ToolFactor, set = f, f, true
	}
	if v := os.Getenv("REPLAY_FACT_CAP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("REPLAY_FACT_CAP=%q: want a token count > 0", v)
		}
		e.FactTokenCap, arm.FactTokenCap, set = n, n, true
	}
	if v := os.Getenv("REPLAY_USER_BOOST"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			t.Fatalf("REPLAY_USER_BOOST=%q: want a factor > 0", v)
		}
		e.UserBoost, arm.UserBoost, set = f, f, true
	}
	if v := os.Getenv("REPLAY_USER_BOOST_TYPES"); v != "" {
		qts, err := qa.ParseQuestionTypes(v)
		if err != nil {
			t.Fatalf("REPLAY_USER_BOOST_TYPES=%q: %v", v, err)
		}
		e.UserBoostTypes, arm.UserBoostTypes, set = qts, v, true
	}
	switch v := os.Getenv("REPLAY_USER_BOOST_NO_TOOL_STORE"); v {
	case "":
	case "1":
		e.UserBoostNoToolStore, arm.UserBoostNoTool, set = true, true, true
	default:
		t.Fatalf("REPLAY_USER_BOOST_NO_TOOL_STORE=%q: want 1 or unset", v)
	}
	switch v := os.Getenv("REPLAY_USER_BOOST_PROVENANCE"); v {
	case "":
	case db.UserBoostPerson, db.UserBoostAgentMessage:
		e.UserBoostProvenance, arm.UserBoostProv, set = v, v, true
	default:
		t.Fatalf("REPLAY_USER_BOOST_PROVENANCE=%q: want %s, %s or unset", v, db.UserBoostPerson, db.UserBoostAgentMessage)
	}
	if v := os.Getenv("REPLAY_FUSION"); v != "" {
		if v != "rrf" {
			t.Fatalf("REPLAY_FUSION=%q: want rrf or unset", v)
		}
		e.Fusion, arm.Fusion, set = v, v, true
	}
	if v := os.Getenv("REPLAY_REGEX_SET"); v != "" {
		if v != "reduced" {
			t.Fatalf("REPLAY_REGEX_SET=%q: want reduced or unset", v)
		}
		e.RegexSet, arm.RegexSet, set = v, v, true
	}
	if v := os.Getenv("REPLAY_CLASSIFIER"); v != "" {
		if v != "embed" {
			t.Fatalf("REPLAY_CLASSIFIER=%q: want embed or unset", v)
		}
		e.Classifier, arm.Classifier, set = v, v, true
	}
	if flag("REPLAY_SCOPE_IN_INDEX") {
		e.ScopeInIndex, arm.ScopeInIndex = []string{replayScopeProject}, true
	}
	if v := os.Getenv("REPLAY_FUSION_WEIGHTS"); v != "" {
		if v != db.FusionWeightsLists && v != db.FusionWeightsFused {
			t.Fatalf("REPLAY_FUSION_WEIGHTS=%q: want lists, fused or unset", v)
		}
		e.FusionWeights, arm.FusionWeights, set = v, v, true
	}
	if v := os.Getenv("REPLAY_DROP_COMMON"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f >= 1 {
			t.Fatalf("REPLAY_DROP_COMMON=%q: want a fraction in (0, 1)", v)
		}
		e.DropCommonFraction, arm.DropCommonFraction, set = f, f, true
	}
	// SHMEM_EXP_LOCATION_PRIOR (a strength > 0) turns on the location
	// prior, with the replay's own working folder as the asker's (a
	// benchmark's facts carry no folder, so it should change nothing).
	// SHMEM_EXP_BRANCH_PRIOR is its branch-only variant, read the same way.
	for _, env := range []string{"SHMEM_EXP_LOCATION_PRIOR", "SHMEM_EXP_BRANCH_PRIOR"} {
		v := os.Getenv(env)
		if v == "" {
			continue
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			t.Fatalf("%s=%q: want a strength > 0", env, v)
		}
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		only := env == "SHMEM_EXP_BRANCH_PRIOR"
		e.Location, arm.LocationPrior, set = &db.LocationPrior{Cwd: wd, Strength: f, BranchOnly: only}, f, true
		arm.BranchPriorOnly = arm.BranchPriorOnly || only
	}
	if v := os.Getenv("REPLAY_ABLATE"); v != "" {
		if err := e.Ablate(v); err != nil {
			t.Fatalf("REPLAY_ABLATE=%q: %v", v, err)
		}
		arm.Ablate, set = v, true
		arm.TimeFilter = e.TimeFilter
		if arm.TimeFilter == "" {
			arm.TimeFilter = "default"
		}
		arm.NoRecency, arm.CappedPath = e.NoRecency, e.CappedPath
	}
	if v := os.Getenv("REPLAY_RECENCY"); v != "" {
		switch v {
		case "lift-1d":
			e.Recency, e.RecencyHalfLife = qa.RecencyLift, 24*time.Hour
		case "lift-7d":
			e.Recency, e.RecencyHalfLife = qa.RecencyLift, 7*24*time.Hour
		case qa.RecencyExpand, qa.RecencyExpandTopic, qa.RecencyExpandPartial, qa.RecencyExpandTopicPartial, qa.RecencyTopic:
			e.Recency = v
		default:
			t.Fatalf("REPLAY_RECENCY=%q: want lift-1d, lift-7d, expand, expand-topic, expand-partial, expand-topic-partial or topic", v)
		}
		arm.Recency, set = v, true
		switch g := envOr("REPLAY_RECENCY_GATE", "all"); g {
		case "all":
		case "detector":
			e.RecencyDetect = true
		default:
			t.Fatalf("REPLAY_RECENCY_GATE=%q: want all or detector", g)
		}
		arm.RecencyGate = envOr("REPLAY_RECENCY_GATE", "all")
	}
	switch v := os.Getenv("REPLAY_USER_BOOST_ORACLE"); v {
	case "":
	case "half", "any":
		if e.NoUserBoost || e.UserBoost > 0 {
			t.Fatal("REPLAY_USER_BOOST_ORACLE sets the boost per question; unset REPLAY_NO_USER_BOOST and REPLAY_USER_BOOST")
		}
		arm.UserBoostOracle = v
	default:
		t.Fatalf("REPLAY_USER_BOOST_ORACLE=%q: want half, any or unset", v)
	}
	pl, err := qa.ParseParentLink(os.Getenv(qa.ParentLinkEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ParentLinkEnv, err)
	}
	if pl != nil {
		t.Logf("%s=%s", qa.ParentLinkEnv, os.Getenv(qa.ParentLinkEnv))
		e.ParentLink, set = pl, true
	}
	rp, err := qa.ParseRecencyPrior(os.Getenv(qa.RecencyPriorEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.RecencyPriorEnv, err)
	}
	if rp != nil {
		t.Logf("%s=%s", qa.RecencyPriorEnv, os.Getenv(qa.RecencyPriorEnv))
		e.RecencyPrior, set = rp, true
	}
	h, err := qa.ParseHybrid(os.Getenv(qa.HybridEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.HybridEnv, err)
	}
	if h != nil {
		t.Logf("%s=%s", qa.HybridEnv, os.Getenv(qa.HybridEnv))
		e.Hybrid, set = h, true
	}
	tc, err := qa.ParseTrigramCand(os.Getenv(qa.TrigramCandEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.TrigramCandEnv, err)
	}
	if tc != nil {
		t.Logf("%s=%s", qa.TrigramCandEnv, os.Getenv(qa.TrigramCandEnv))
		e.TrigramCand, set = tc, true
	}
	sl, err := qa.ParseSizeLimit(os.Getenv(qa.SizeLimitEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.SizeLimitEnv, err)
	}
	if sl != nil {
		t.Logf("%s=%s", qa.SizeLimitEnv, os.Getenv(qa.SizeLimitEnv))
		e.SizeLimit, set = sl, true
	}
	nd, err := qa.ParseNearDup(os.Getenv(qa.NearDupEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.NearDupEnv, err)
	}
	if nd != nil {
		t.Logf("%s=%s", qa.NearDupEnv, os.Getenv(qa.NearDupEnv))
		e.NearDup, set = nd, true
	}
	loc, err := qa.ParseLocality(os.Getenv(qa.LocalityEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.LocalityEnv, err)
	}
	if loc != nil {
		t.Logf("%s=%s", qa.LocalityEnv, os.Getenv(qa.LocalityEnv))
		e.Locality, set = loc, true
		tail, err := qa.ParseLocTail(os.Getenv(qa.LocTailEnv))
		if err != nil {
			t.Fatalf("%s: %v", qa.LocTailEnv, err)
		}
		if tail != "" {
			t.Logf("%s=%s", qa.LocTailEnv, tail)
			e.Locality.Tail = tail
		}
	}
	if qe := queryExpansionFromEnv(t); qe != nil {
		e.QueryExpansion, set = qe, true
	}
	rr, err := qa.ParseRerank(os.Getenv(qa.RerankEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.RerankEnv, err)
	}
	if rr != nil {
		t.Logf("%s=%s", qa.RerankEnv, os.Getenv(qa.RerankEnv))
		e.Rerank, set = rr, true
	}
	if extractBulletsFromEnv(t) {
		t.Logf("%s=1", extractBulletsEnv)
		applyExtractBullets(t, &e)
		set = true
	}
	if v := assembleFromEnv(t); v != "" {
		t.Logf("%s=%s", assembleEnv, v)
		applyAssemble(t, &e, v)
		set = true
	}
	if !set {
		return nil, arm
	}
	return &e, arm
}

// replayOracleExperiment is the experiment one question runs under
// REPLAY_USER_BOOST_ORACLE: the run's own when the question keeps the
// boost, and a copy with NoUserBoost otherwise. It records the decision.
func replayOracleExperiment(run *replayRun, s *replayStore, rec *replayRecord) *qa.Experiment {
	mode := run.arm.UserBoostOracle
	if mode == "" {
		return run.exp
	}
	n := 0
	for _, e := range rec.EvidenceTurns {
		if s.userTurns[e] {
			n++
		}
	}
	on := n >= 1 && (mode == "any" || 2*n >= len(rec.EvidenceTurns))
	rec.OracleBoost, rec.EvidenceUserTurns = &on, &n
	if on {
		return run.exp
	}
	var e qa.Experiment
	if run.exp != nil {
		e = *run.exp
	}
	e.NoUserBoost = true
	return &e
}

type replayFlags struct {
	// Excluded names why a question is not scored: "abstention",
	// "adversarial" or "no_evidence". Empty when scored.
	Excluded    string `json:"excluded,omitempty"`
	Abstention  bool   `json:"abstention,omitempty"`
	Adversarial bool   `json:"adversarial,omitempty"`
	NoEvidence  bool   `json:"no_evidence,omitempty"`
	// UnresolvedEvidence lists gold labels that match no turn in the store;
	// they are dropped from evidence_turns.
	UnresolvedEvidence []string `json:"unresolved_evidence,omitempty"`
	// DuplicateTurns counts store facts that repeat an earlier fact's turn
	// key (LongMemEval haystacks that list a session twice).
	DuplicateTurns int `json:"duplicate_turns,omitempty"`
	// CaptionEvidence marks a LoCoMo question whose gold turns include an
	// image caption the loader does not ingest (it stores text only).
	CaptionEvidence bool `json:"caption_evidence,omitempty"`
}

// replayReader lets Ask run its retrieval; the answer is a constant.
type replayReader struct{ *llm.MockLLM }

func (replayReader) Generate(string) (string, error) { return "none", nil }
func (replayReader) CanGenerate() bool               { return true }

// replayAskOptions is the AskOptions every replayed question is asked with:
// the question's "now" and, unless REPLAY_TRACE=off, a fresh trace.
func replayAskOptions(now time.Time, mode string, exp *qa.Experiment) qa.AskOptions {
	return qa.AskOptions{Now: now, SkipTrimWarning: true, Trace: newReplayTrace(mode), Experiment: exp}
}

// replayAttachTrace adds the trace to the record at the REPLAY_TRACE level:
// the summary for summary and full, and the whole trace for full.
// rec.FactIDs and rec.EvidenceTurns must already be set.
func replayAttachTrace(rec *replayRecord, s *replayStore, tr *qa.AskTrace, mode string) {
	if tr == nil || mode == "off" {
		return
	}
	rec.replayTraceSummary = summarizeReplayTrace(tr, s.turnOf, rec.FactIDs, rec.EvidenceTurns)
	if mode == "full" {
		rec.Trace = tr
	}
}

// replayNamespace seeds the name-based fact ids.
var replayNamespace = uuid.MustParse("5f0c3c1e-8a52-4d7e-9a43-2b7e6a1d0c55")

// replayFactID is a stable fact id for one turn of one store.
func replayFactID(bench, scope, turn string) types.FactID {
	return types.FactID(uuid.NewSHA1(replayNamespace, []byte(bench+"\x00"+scope+"\x00"+turn)).String())
}

// replayStore is a built store plus the turn key of every fact in it.
type replayStore struct {
	db     *db.MemoryDB
	dir    string
	turnOf map[string]string // fact id -> turn key
	turns  map[string]bool   // every turn key in the store
	// userTurns holds the turn keys of user-sourced facts.
	userTurns map[string]bool
	facts     int
	buildMs   float64
	// duplicates counts facts whose turn key repeats an earlier fact's.
	duplicates int
}

func (s *replayStore) close() {
	s.db.Close()
	os.RemoveAll(s.dir)
}

// buildReplayStore assigns each fact its stable id and inserts the batch
// into a fresh store. turnKey gives a fact's turn key.
func buildReplayStore(t *testing.T, bench, scope string, facts []types.Fact, turnKey func(types.Fact) string) *replayStore {
	t.Helper()
	dir, err := os.MkdirTemp("", "shmem-replay-")
	if err != nil {
		t.Fatal(err)
	}
	s := &replayStore{dir: dir}
	// A repeated key (a LongMemEval haystack that lists one session twice)
	// is a second fact, as in the benchmark harness, so it gets its own id;
	// both copies map back to the same turn.
	s.turnOf, s.turns, s.duplicates = assignTurnIDs(bench, scope, facts, turnKey)
	s.userTurns = map[string]bool{}
	for _, f := range facts {
		if f.Source == types.SourceUser {
			s.userTurns[s.turnOf[string(f.ID)]] = true
		}
	}
	if os.Getenv("REPLAY_SCOPE_IN_INDEX") == "1" {
		for i := range facts {
			facts[i].Project = replayScopeProject
		}
	}
	start := time.Now()
	s.db, err = db.NewMemoryDB(dir, llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		t.Fatalf("create store %s: %v", scope, err)
	}
	if _, err := s.db.InsertBatch(facts); err != nil {
		t.Fatalf("insert %s: %v", scope, err)
	}
	s.buildMs = float64(time.Since(start).Microseconds()) / 1000.0
	s.facts, _ = s.db.Len()
	return s
}

// replayAsk runs Ask's retrieval for one question and fills the record's
// retrieval and scoring fields. rec.EvidenceTurns must already be set.
func replayAsk(t *testing.T, run *replayRun, s *replayStore, rec *replayRecord, now time.Time) {
	t.Helper()
	p, err := qa.NewPipeline(s.db, replayReader{llm.NewMockLLM()})
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	opts := replayAskOptions(now, run.traceMode, replayRerankHooks(t, replayOracleExperiment(run, s, rec), s, rec.QuestionID))
	rec.Arm = run.arm
	if run.arm.Recency != "" {
		rw := qa.DetectRecentWork(rec.Question)
		rec.RecentWork = &rw
	}
	res, err := p.Ask(rec.Question, 0, nil, opts)
	if err != nil {
		rec.Error = err.Error()
	}
	if n := rewriteMisses.Load(); n > 0 {
		t.Fatalf("rewrite cache: %d questions had no entry", n)
	}
	rec.Now = now.Format(time.RFC3339)
	rec.RegexType = string(res.QuestionType)
	rec.FactsConsulted = res.FactsConsulted
	rec.FactsDropped = res.FactsDropped
	rec.FactsExcerpted = res.FactsExcerpted
	rec.RetrievalMs = res.RetrievalMs
	rec.StoreFacts = s.facts
	rec.StoreBuildMs = s.buildMs
	rec.Flags.DuplicateTurns = s.duplicates
	rec.FactIDs = append([]string{}, res.FactIDs...)
	rec.ReturnedTurns = []string{}
	got := map[string]bool{}
	for _, id := range res.FactIDs {
		key, ok := s.turnOf[id]
		if !ok {
			key = "?" + id
		}
		rec.ReturnedTurns = append(rec.ReturnedTurns, key)
		got[key] = true
	}
	rec.RetrievedEvidence = []string{}
	for _, e := range rec.EvidenceTurns {
		if got[e] {
			rec.RetrievedEvidence = append(rec.RetrievedEvidence, e)
		}
	}
	replayAttachTrace(rec, s, opts.Trace, run.traceMode)
	if tr := opts.Trace; tr != nil {
		rec.Classifier, rec.EmbedClassify = tr.Classifier, tr.EmbedClassify
		if n := len(tr.Recalls); n > 0 && tr.Recalls[n-1].Trace != nil {
			rec.StoreHasTool = tr.Recalls[n-1].Trace.StoreHasTool
		}
	}

	if rec.Flags.Excluded == "" && len(rec.EvidenceTurns) == 0 {
		rec.Flags.NoEvidence = true
		rec.Flags.Excluded = "no_evidence"
	}
	rec.Scored = rec.Flags.Excluded == ""
}

// replayRerankHooks returns exp with a per-question copy of its rerank
// carrying the REPLAY_RERANK_DUMP and REPLAY_RERANK_EXTERNAL hooks, or exp
// unchanged when neither is set or there is no rerank.
func replayRerankHooks(t *testing.T, exp *qa.Experiment, s *replayStore, qid string) *qa.Experiment {
	dump, ext := os.Getenv("REPLAY_RERANK_DUMP"), os.Getenv("REPLAY_RERANK_EXTERNAL")
	if exp == nil || exp.Rerank == nil || (dump == "" && ext == "") {
		return exp
	}
	e := *exp
	rr := *exp.Rerank
	if dump != "" {
		rr.Dump = func(rows []qa.RerankRow) {
			turns := make([]string, len(rows))
			for i, r := range rows {
				turns[i] = s.turnOf[string(r.ID)]
			}
			replayDumpRerank(t, dump, qid, rows, turns)
		}
	}
	if ext != "" {
		rr.External = replayRerankExternal(t, ext)[qid]
	}
	e.Rerank = &rr
	return &e
}

var replayRerankDumpMu sync.Mutex

func replayDumpRerank(t *testing.T, path, qid string, rows []qa.RerankRow, turns []string) {
	replayRerankDumpMu.Lock()
	defer replayRerankDumpMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Errorf("rerank dump: %v", err)
		return
	}
	defer f.Close()
	line, _ := json.Marshal(map[string]any{"record": qid, "rows": rows, "turns": turns})
	f.Write(append(line, '\n'))
}

var (
	replayRerankExtOnce sync.Once
	replayRerankExt     map[string]map[types.FactID]float64
)

func replayRerankExternal(t *testing.T, path string) map[string]map[types.FactID]float64 {
	replayRerankExtOnce.Do(func() {
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &replayRerankExt)
		}
		if err != nil {
			t.Fatalf("REPLAY_RERANK_EXTERNAL: %v", err)
		}
	})
	return replayRerankExt
}

// replayRun carries one run's question selection, output, and store totals.
type replayRun struct {
	sel       *replaySelector
	traceMode string
	exp       *qa.Experiment
	arm       replayArm
	emit      func(replayRecord)
	stores    int
	buildMs   float64
}

// build builds a store and adds it to the run's totals.
func (r *replayRun) build(t *testing.T, bench, scope string, facts []types.Fact, turnKey func(types.Fact) string) *replayStore {
	t.Helper()
	s := buildReplayStore(t, bench, scope, facts, turnKey)
	r.stores++
	r.buildMs += s.buildMs
	return s
}

// replaySelector applies REPLAY_IDS and REPLAY_LIMIT in dataset order.
type replaySelector struct {
	ids   map[string]bool
	limit int
	taken int
}

func newReplaySelector(t *testing.T) *replaySelector {
	t.Helper()
	sel := &replaySelector{}
	if v := os.Getenv("REPLAY_LIMIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("REPLAY_LIMIT=%q is not a positive integer", v)
		}
		sel.limit = n
	}
	if path := os.Getenv("REPLAY_IDS"); path != "" {
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("REPLAY_IDS: %v", err)
		}
		defer f.Close()
		sel.ids = map[string]bool{}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if s := strings.TrimSpace(sc.Text()); s != "" && !strings.HasPrefix(s, "#") {
				sel.ids[s] = true
			}
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("REPLAY_IDS: %v", err)
		}
	}
	return sel
}

// want reports whether a question is selected and, if so, counts it.
func (s *replaySelector) want(id string) bool {
	if s.ids != nil && !s.ids[id] {
		return false
	}
	if s.limit > 0 && s.taken >= s.limit {
		return false
	}
	s.taken++
	return true
}

func TestRetrievalReplay(t *testing.T) {
	bench := os.Getenv("REPLAY_BENCH")
	if bench == "" {
		t.Skip("set REPLAY_BENCH=lme|locomo|beam to run the retrieval replay")
	}
	outPath := os.Getenv("REPLAY_OUTPUT")
	if outPath == "" {
		outPath = filepath.Join(os.TempDir(), "replay-"+bench+".jsonl")
	}
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)

	var recs []replayRecord
	emit := func(rec replayRecord) {
		if err := enc.Encode(rec); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}

	start := time.Now()
	run := &replayRun{sel: newReplaySelector(t), traceMode: replayTraceMode(t), emit: emit}
	run.exp, run.arm = replayExperiment(t)
	t.Logf("arm %+v", run.arm)
	switch bench {
	case "lme":
		replayLongMemEval(t, run)
	case "locomo":
		replayLoCoMo(t, run)
	case "beam":
		replayBEAM(t, run)
	default:
		t.Fatalf("REPLAY_BENCH=%q: want lme, locomo or beam", bench)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	reportReplay(t, recs, run, time.Since(start))
	t.Logf("wrote %d records to %s", len(recs), outPath)
}

// reportReplay logs counts and a first evidence-recall summary.
func reportReplay(t *testing.T, recs []replayRecord, run *replayRun, wall time.Duration) {
	excluded := map[string]int{}
	var scored, allGold, errs, unresolved, caption int
	var recall, retrievalMs float64
	for _, r := range recs {
		if r.Error != "" {
			errs++
		}
		if len(r.Flags.UnresolvedEvidence) > 0 {
			unresolved++
		}
		if r.Flags.CaptionEvidence {
			caption++
		}
		retrievalMs += r.RetrievalMs
		if !r.Scored {
			excluded[r.Flags.Excluded]++
			continue
		}
		scored++
		recall += float64(len(r.RetrievedEvidence)) / float64(len(r.EvidenceTurns))
		if len(r.RetrievedEvidence) == len(r.EvidenceTurns) {
			allGold++
		}
	}
	reasons := make([]string, 0, len(excluded))
	for k, v := range excluded {
		reasons = append(reasons, fmt.Sprintf("%s=%d", k, v))
	}
	sort.Strings(reasons)
	t.Logf("questions emitted %d, scored %d, excluded [%s], ask errors %d", len(recs), scored, strings.Join(reasons, " "), errs)
	t.Logf("questions with unresolved evidence labels %d, with caption evidence %d", unresolved, caption)
	t.Logf("wall %.1fs, %d stores built in %.1fs, retrieval %.1fs",
		wall.Seconds(), run.stores, run.buildMs/1000, retrievalMs/1000)
	if scored > 0 {
		t.Logf("scored: mean evidence recall %.4f, all gold retrieved %.4f (%d/%d)",
			recall/float64(scored), float64(allGold)/float64(scored), allGold, scored)
	}
	reportReplayTrace(t, recs)
}

// reportReplayTrace checks that no traced final ranking was truncated, so
// every evidence rank is exact, and logs the padded share of returned facts.
func reportReplayTrace(t *testing.T, recs []replayRecord) {
	var traced, recalls, truncated, maxStore, returned, padded int
	for _, r := range recs {
		if r.replayTraceSummary == nil {
			continue
		}
		traced++
		for _, rc := range r.Recalls {
			recalls++
			maxStore = max(maxStore, rc.StoreLen)
			if rc.FinalListed < rc.FinalTotal {
				truncated++
			}
		}
		returned += len(r.ReturnedKind)
		padded += r.ReturnedPadded
	}
	if traced == 0 {
		return
	}
	t.Logf("trace: %d questions, %d recalls, largest store %d facts, trace top_k %d, truncated final rankings %d",
		traced, recalls, maxStore, replayTraceTopK, truncated)
	if truncated > 0 {
		t.Errorf("%d final rankings were truncated by the trace's top_k %d; evidence ranks are incomplete", truncated, replayTraceTopK)
	}
	if returned > 0 {
		t.Logf("trace: returned facts %d, padded %d (%.4f)", returned, padded, float64(padded)/float64(returned))
	}
}

// --- LongMemEval ---

func replayLongMemEval(t *testing.T, run *replayRun) {
	items := loadLongMemEval(t)
	for _, item := range items {
		if !run.sel.want(item.QuestionID) {
			continue
		}
		facts := allFactsForItem(item)
		s := run.build(t, "lme", item.QuestionID, facts, lmeTurnKey)
		rec := replayRecord{
			Benchmark:        "lme",
			QuestionID:       item.QuestionID,
			Question:         item.Question,
			QuestionType:     item.QuestionType,
			EvidenceTurns:    []string{},
			EvidenceSessions: item.AnswerSessionIDs,
		}
		for si, sess := range item.HaystackSessions {
			if si >= len(item.HaystackSessionIDs) {
				break
			}
			for ti, turn := range sess {
				if !turn.HasAnswer {
					continue
				}
				key := fmt.Sprintf("%s:%d", item.HaystackSessionIDs[si], ti)
				if s.turns[key] {
					rec.EvidenceTurns = append(rec.EvidenceTurns, key)
				} else {
					rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, key)
				}
			}
		}
		if strings.HasSuffix(item.QuestionID, "_abs") {
			rec.Flags.Abstention = true
			rec.Flags.Excluded = "abstention"
		}
		replayAsk(t, run, s, &rec, parseLMEDate(item.QuestionDate))
		s.close()
		run.emit(rec)
	}
}

// --- LoCoMo ---

// setLocomoSessionIDs gives conversation ci's facts a session_id like
// LongMemEval's and BEAM's, "c<ci>-s<session_idx>", for session neighbours.
// Metadata only, so ranking is unchanged.
func setLocomoSessionIDs(facts []types.Fact, ci int) {
	for i := range facts {
		facts[i].Metadata["session_id"] = fmt.Sprintf("c%d-s%s", ci, facts[i].Metadata["session_idx"])
	}
}

var locomoCategoryNames = map[int]string{
	1: "single_hop", 2: "temporal", 3: "multi_hop", 4: "open_domain", 5: "adversarial",
}

// locomoDiaRe matches a dia_id, tolerating the malformed spellings in the
// evidence labels ("D:11:26", "D30:05", several ids in one string).
var locomoDiaRe = regexp.MustCompile(`D:?(\d+):(\d+)`)

// normalizeLocomoEvidence splits evidence labels into normalised dia_ids
// ("D<session>:<turn>", no leading zeros, de-duplicated, in order) and the
// labels that contain no dia_id at all.
func normalizeLocomoEvidence(labels []string) (ids, unparsed []string) {
	seen := map[string]bool{}
	for _, l := range labels {
		ms := locomoDiaRe.FindAllStringSubmatch(l, -1)
		if len(ms) == 0 {
			unparsed = append(unparsed, l)
			continue
		}
		for _, m := range ms {
			sess, _ := strconv.Atoi(m[1])
			turn, _ := strconv.Atoi(m[2])
			id := fmt.Sprintf("D%d:%d", sess, turn)
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids, unparsed
}

// normalizeLocomoDiaID normalises one turn's dia_id, or returns it as is.
func normalizeLocomoDiaID(dia string) string {
	if ids, _ := normalizeLocomoEvidence([]string{dia}); len(ids) == 1 {
		return ids[0]
	}
	return dia
}

func replayLoCoMo(t *testing.T, run *replayRun) {
	path := os.Getenv("LOCOMO_PATH")
	if path == "" {
		t.Skip("set LOCOMO_PATH to locomo10.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read LoCoMo: %v", err)
	}
	var dataset locomoDataset
	if err := json.Unmarshal(data, &dataset); err != nil {
		t.Fatalf("parse LoCoMo: %v", err)
	}
	sum := sha256.Sum256(data)
	t.Logf("LoCoMo: %s sha256 %s, %d conversations", filepath.Base(path), hex.EncodeToString(sum[:]), len(dataset))

	for ci, conv := range dataset {
		var want []int
		for qi := range conv.QA {
			if run.sel.want(fmt.Sprintf("c%d-q%d", ci, qi)) {
				want = append(want, qi)
			}
		}
		if len(want) == 0 {
			continue
		}
		captioned := locomoCaptionedTurns(conv.Conversation)
		facts := loadLocomoFacts(conv.Conversation, ci, "")
		setLocomoSessionIDs(facts, ci)
		var latest time.Time
		for _, f := range facts {
			if f.Timestamp.After(latest) {
				latest = f.Timestamp
			}
		}
		scope := fmt.Sprintf("c%d", ci)
		s := run.build(t, "locomo", scope, facts, locomoTurnKey)
		for _, qi := range want {
			q := conv.QA[qi]
			rec := replayRecord{
				Benchmark:      "locomo",
				QuestionID:     fmt.Sprintf("c%d-q%d", ci, qi),
				ConversationID: scope,
				Question:       q.Question,
				QuestionType:   locomoCategoryNames[q.Category],
				EvidenceTurns:  []string{},
			}
			ids, unparsed := normalizeLocomoEvidence(q.Evidence)
			rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, unparsed...)
			for _, id := range ids {
				if !s.turns[id] {
					rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, id)
					continue
				}
				rec.EvidenceTurns = append(rec.EvidenceTurns, id)
				if captioned[id] {
					rec.Flags.CaptionEvidence = true
				}
			}
			if q.Category == 5 {
				rec.Flags.Adversarial = true
				rec.Flags.Excluded = "adversarial"
			}
			replayAsk(t, run, s, &rec, latest)
			run.emit(rec)
		}
		s.close()
	}
}

// locomoCaptionedTurns returns the normalised dia_ids of turns that carry
// an image caption (blip_caption).
func locomoCaptionedTurns(conv map[string]interface{}) map[string]bool {
	out := map[string]bool{}
	for key, v := range conv {
		if !strings.HasPrefix(key, "session_") || strings.HasSuffix(key, "date_time") {
			continue
		}
		turns, ok := v.([]interface{})
		if !ok {
			continue
		}
		for _, raw := range turns {
			turn, ok := raw.(map[string]interface{})
			if !ok {
				continue
			}
			if c, _ := turn["blip_caption"].(string); c != "" {
				dia, _ := turn["dia_id"].(string)
				out[normalizeLocomoDiaID(dia)] = true
			}
		}
	}
	return out
}

// --- BEAM ---

func replayBEAM(t *testing.T, run *replayRun) {
	path := os.Getenv("BEAM_PATH")
	if path == "" {
		t.Skip("set BEAM_PATH to a BEAM bucket file exported with evidence labels (scripts/export-beam.py)")
	}
	convs, digest := loadBEAMFile(t, path)
	t.Logf("BEAM: %s sha256 %s, %d conversations", filepath.Base(path), digest, len(convs))
	labeled := 0
	for _, c := range convs {
		for _, q := range c.Questions {
			if len(q.SourceChatIDsFlat) > 0 {
				labeled++
			}
		}
	}
	if labeled == 0 {
		t.Fatalf("%s has no source_chat_ids labels; re-export it with scripts/export-beam.py", path)
	}

	for _, conv := range convs {
		var want []int
		for qi := range conv.Questions {
			if run.sel.want(fmt.Sprintf("%s-q%d", conv.ConversationID, qi)) {
				want = append(want, qi)
			}
		}
		if len(want) == 0 {
			continue
		}
		facts, _, _ := beamFacts(conv, "beam")
		s := run.build(t, "beam", conv.ConversationID, facts, beamTurnKey)
		now := beamLastAnchor(conv)
		for _, qi := range want {
			q := conv.Questions[qi]
			rec := replayRecord{
				Benchmark:      "beam",
				QuestionID:     fmt.Sprintf("%s-q%d", conv.ConversationID, qi),
				ConversationID: conv.ConversationID,
				Question:       q.Question,
				QuestionType:   q.Type,
				EvidenceTurns:  []string{},
			}
			if len(q.SourceChatIDs) > 0 && string(q.SourceChatIDs) != "null" {
				rec.EvidenceRoles = q.SourceChatIDs
			}
			for _, id := range q.SourceChatIDsFlat {
				key := strconv.Itoa(id)
				if s.turns[key] {
					rec.EvidenceTurns = append(rec.EvidenceTurns, key)
				} else {
					rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, key)
				}
			}
			if q.Type == "abstention" {
				rec.Flags.Abstention = true
				rec.Flags.Excluded = "abstention"
			}
			replayAsk(t, run, s, &rec, now)
			run.emit(rec)
		}
		s.close()
	}
}
