package benchmarks

// No-model retrieval replay of real, hand-labelled `shmem ask` questions.
//
// Each labelled record is a question a coding agent asked shmem, the time it
// was asked, and the ids of the stored facts that answer it. For each record
// this harness rebuilds the store as it stood when the question was asked,
// runs qa.Pipeline.Ask with a reader that returns a constant (no model call),
// and writes one JSON line saying where each evidence fact landed: in the
// facts the reader would see, in the longer ranked candidate list, or
// nowhere.
//
//	ASKED_SOURCE=<source> ASKED_DATASET=records.jsonl ASKED_STORE=shmem.db \
//	ASKED_OUTPUT=out.jsonl [ASKED_ARMS=baseline,...] \
//	  go test -tags sqlite_fts5 -run '^TestAskedReplay$' -v -timeout 0 ./benchmarks/
//
// Environment:
//
//	ASKED_SOURCE         Only records whose "source" equals this are replayed.
//	                     Unset skips the test.
//	ASKED_DATASET        The labelled records (JSONL). Records with status
//	                     approved or corrected and non-empty label.evidence
//	                     are used.
//	ASKED_STORE          The source's shmem SQLite file. Read only: it is
//	                     copied into the work directory and only the copy is
//	                     opened.
//	ASKED_OUTPUT         JSONL output path (required). Never a committed path:
//	                     records carry fact ids.
//	ASKED_ARMS           Comma-separated arms (default "baseline"); see
//	                     askedArm. Every arm but baseline is a perfect-filter
//	                     upper limit that reads the answer key.
//	ASKED_SCOPE          log (default): scope each record like its logged call
//	                     (see askedScopeFromLog); global: no project scope; or
//	                     a comma-separated project list for every record.
//	ASKED_CUTOFF         log (default) or minute: the as-of cutoff (below).
//	ASKED_DEFAULT_SCOPE  Scope when the call log has no entry for a record:
//	                     global (default) or a comma-separated project list.
//	ASKED_ACCOUNT        The asker's account identity, listed after the
//	                     logged caller in AskOptions.Asker.
//	ASKED_CANDIDATES     Candidates written per record (default 500); ranks
//	                     are computed over the whole list either way.
//	ASKED_IDS            File of record ids to keep, one per line.
//	ASKED_LIMIT          Keep only the first N records (after ASKED_IDS).
//	ASKED_WORKDIR        Work directory for the store copies (default a new
//	                     directory under the OS temp dir, removed at the end).
//	ASKED_WINDOW_TZ      IANA zone the label_window arm reads label.time_window
//	                     in (default UTC); the labels carry no zone.
//	ASKED_SCOPE_IN_INDEX 1: apply each record's scope inside retrieval
//	                     (qa.Experiment.ScopeInIndex), so candidates and the
//	                     top-N cut come from in-scope facts only; the
//	                     after-recall filter still runs. Records then carry
//	                     scope_in_index. A broadened (unscoped) retry runs
//	                     without it.
//	ASKED_FUSION_WEIGHTS lists or fused: keep the user boost and the
//	                     down-weighting when the index rankings are fused
//	                     by rank (qa.Experiment.FusionWeights); it applies
//	                     to a broadened retry too. Records then carry
//	                     fusion_weights.
//	ASKED_USER_BOOST     A factor > 0 that replaces the keyword index's
//	                     user boost of 2 (qa.Experiment.UserBoost; 1 turns
//	                     it off); it applies to a broadened retry too.
//	                     Records then carry user_boost.
//	ASKED_USER_BOOST_TYPES  Comma-separated question types ("self,
//	                     preference") that keep the user boost; every other
//	                     routed type gets none (qa.Experiment.UserBoostTypes).
//	                     Records then carry user_boost_types; regex_type
//	                     says whether a record's question kept the boost.
//	ASKED_USER_BOOST_NO_TOOL_STORE  1: keep the user boost only while the
//	                     as-of store holds no tool-output facts
//	                     (qa.Experiment.UserBoostNoToolStore); it applies to
//	                     a broadened retry too. Records then carry
//	                     user_boost_no_tool_store, and store_has_tool says
//	                     whether the served recall dropped the boost.
//	ASKED_USER_BOOST_PROVENANCE  person or agent-message: boost only user
//	                     turns of that origin, and not facts that merely
//	                     carry "[user]" (qa.Experiment.UserBoostProvenance);
//	                     it applies to a broadened retry too. Records then
//	                     carry user_boost_provenance.
//	ASKED_USER_BOOST_ORACLE  half or any: an answer-key upper bound, not a
//	                     setting. Each record keeps the production user
//	                     boost when its labelled evidence is person-typed
//	                     (db.PersonTyped on the as-of store's copy of each
//	                     evidence fact; twins are not read) - for half
//	                     when at least half of its evidence facts are,
//	                     for any when at least one is - and runs as under
//	                     ASKED_USER_BOOST=1 otherwise; it applies to a
//	                     broadened retry too. A missing evidence fact
//	                     counts as not person-typed. Records then carry
//	                     user_boost_oracle, oracle_boost and
//	                     evidence_person_typed. Not combinable with
//	                     ASKED_USER_BOOST.
//	ASKED_ABLATE         Comma-separated rules to switch off
//	                     (qa.Experiment.Ablate: tool-demotion, echo-demotion,
//	                     expansion, floor-pad, type-budgets, recency,
//	                     time-filter, full-scan); it applies to a broadened
//	                     retry too. Records then carry ablate.
//	ASKED_CANDIDATE_LIMIT  A count > 0 that replaces each index's candidate
//	                     limit on the capped path (qa.Experiment.
//	                     CandidateLimit); larger than the store, it ranks
//	                     every keyword match and every embedded fact, so
//	                     rank_keyword and rank_embedding are unbounded. It
//	                     applies to a broadened retry too. Records then
//	                     carry candidate_limit.
//	ASKED_WEIGHTED_POOL  1: cut each index's candidate pool by its score
//	                     times the question type's down-weights
//	                     (qa.Experiment.WeightedPool), not by its score
//	                     alone. It applies to a broadened retry too.
//	                     Records then carry weighted_pool and
//	                     keyword_depth.
//	ASKED_TOOL_FACTOR    A factor in (0, 1] that replaces the 0.25
//	                     down-weight of tool output for synthesis-type
//	                     questions (qa.Experiment.ToolFactor); it applies
//	                     to a broadened retry too. Records then carry
//	                     tool_factor.
//	ASKED_FACT_CAP       A token count > 0 that caps one fact's share of
//	                     the reader's context in place of half the context
//	                     budget (qa.Experiment.FactTokenCap); it applies to
//	                     a broadened retry too. Records then carry
//	                     fact_token_cap.
//	ASKED_RERANK_DUMP    A file path: under SHMEM_EXP_RERANK, append each
//	                     question's rescored facts and their features
//	                     ({"record", "rows"}, one JSON line each), to fit
//	                     the weights offline. Ids and numbers only.
//	ASKED_RERANK_EXTERNAL A JSON file mapping record ids to fact scores
//	                     ({"<record id>": {"<fact id>": score}}): under
//	                     SHMEM_EXP_RERANK the scores replace the features
//	                     (qa.Rerank.External), for an outside grader's
//	                     upper bound.
//	ASKED_AT_SECONDS     1: a record's asked_at may also carry seconds
//	                     ("2006-01-02 15:04:05", UTC), for records with no
//	                     ask log entry whose cutoff is asked_at itself;
//	                     a minute-precision asked_at parses as before.
//	ASKED_EXCERPT_DUMP   A file path: append each excerpted fact sent
//	                     ({"record", "id", "excerpt"}, one JSON line each),
//	                     for offline checks of what a cut kept. It holds
//	                     fact text; use a scratch path.
//	ASKED_CANDIDATE_DUMP A file path: append one JSON line per record with
//	                     every candidate of the served recall (all ranks,
//	                     not ASKED_CANDIDATES' cut): final score and rank,
//	                     each index's score, the read-time weight, and
//	                     whether it was sent. Ids and numbers only.
//	ASKED_CONTEXT_BUDGET A token count > 0 that lowers the reader's context
//	                     budget (estimated tokens of facts sent) to it
//	                     (qa.Experiment.ContextBudget); the per-fact share
//	                     follows. It applies to a broadened retry too.
//	                     Records then carry context_budget.
//	ASKED_ORACLE_FRONT A JSON file mapping record ids to fact ids
//	                     ({"<record id>": ["<fact id>", ...]}): those facts
//	                     go to the front of the list the context budget
//	                     fills, in rank order, ahead of the rest
//	                     (qa.Experiment.FrontIDs). An answer-key upper
//	                     bound; the caller chooses the ids. Records then
//	                     carry oracle_front (ids given) and
//	                     oracle_front_listed (of them, in the list).
//	ASKED_CONTEXT_LIST 1: records carry context_list, the list the context
//	                     budget filled, in its order, each fact's id and
//	                     the estimated tokens of its stored text.
//	ASKED_FORCE_PROMPT A question type: the reader prompt and the answer
//	                     extraction follow it for every record, retrieval
//	                     keeps the classifier's type (qa.Experiment
//	                     ForceType with ForcePromptOnly). Records then
//	                     carry force_prompt.
//	ASKED_GOLD_TYPES   A JSON file mapping record ids to a question type
//	                     ({"<record id>": "temporal", ...}), the type a
//	                     correct classifier would give (qa.Experiment
//	                     ForceType). Under ASKED_GOLD_SCOPE=all (default)
//	                     every stage of Ask follows it; under prompt only
//	                     the reader prompt and the answer extraction do.
//	                     Records then carry gold_type and gold_scope.
//	ASKED_ORACLE_ONLY  A JSON file mapping record ids to fact ids: the
//	                     reader sees exactly those facts, in that order, in
//	                     place of the retrieved ones (qa.Experiment.OnlyIDs).
//	                     An answer-key upper bound. Records then carry
//	                     oracle_only (ids given).
//	ASKED_CONCISE      1: the reader prompt is built with concise=true, the
//	                     benchmark harnesses' form (qa.Experiment
//	                     .ConcisePrompt). Records then carry concise.
//	ASKED_RECENCY      lift-1d, lift-7d, expand, expand-topic,
//	                     expand-partial, expand-topic-partial or topic:
//	                     favour newer facts (qa.Experiment.Recency, "lift"
//	                     with a half-life of one or seven days, or the form
//	                     of that name; "topic" is the no-recency control),
//	                     for the records
//	                     ASKED_RECENCY_GATE selects; it applies to a
//	                     broadened retry too. Records then carry recency,
//	                     recency_gate, recency_on (whether this record got
//	                     it) and recent_work (qa.DetectRecentWork).
//	ASKED_RECENCY_GATE   all (default): every record; detector: the records
//	                     qa.DetectRecentWork flags (qa.Experiment.
//	                     RecencyDetect); label: an answer-key upper bound,
//	                     not a setting, the records whose label templates
//	                     include recent-activity.
//	ASKED_READER, ASKED_PROMPT_MAP, ASKED_PROMPT_DIR  A model in place of the
//	                     constant reader, a per-question reader prompt, and
//	                     where prompts are written; see
//	                     asked_reader_test.go. Unset: no model is called.
//	SHMEM_EMBED_MODEL    Turns on the embedding index as in production, so
//	                     Recall fuses keyword and embedding rankings (RRF).
//	                     With SHMEM_EMBED_PROVIDER=potion it is local. The
//	                     work copy is embedded once, at the latest cutoff,
//	                     before the first record (timed in the log); each
//	                     later cutoff's deletions drop the deleted facts'
//	                     vectors with them (the vec tables' delete
//	                     triggers), so no record re-embeds. Records then
//	                     carry embed_model.
//
// As-of store. A record is replayed against a copy of the store holding only
// the facts with created_at before its cutoff and a timestamp no later than
// it. The cutoff (ASKED_CUTOFF) is, under "log" (the default), the time the
// store's retrievals log recorded the original call, to the second, falling
// back to asked_at; under "minute", asked_at itself. asked_at is UTC to the
// minute, so it leaves out facts written earlier in the same minute, which
// labels can cite. The copy is made once; records run latest cutoff first, and each
// deletes the facts written after its own cutoff, so the deletions only ever
// grow. Deleting rows (the FTS, time and arrival triggers keep every index
// in step) rather than filtering at recall time reproduces everything the
// store size decides: the full-scan threshold, BM25 statistics, recency
// candidates and temporal neighbours. Project memberships are not rolled
// back: their timestamps record a later backfill, not when a fact joined.
//
// Arms. "baseline" asks the as-of store. Each other arm further deletes the
// facts that do not share the evidence facts' own value of one field, then
// asks the same question:
//
//	session       metadata.session_id (arm undefined when no evidence fact
//	              has one)
//	time:<dur>    timestamp within [first evidence - dur, last evidence + dur]
//	owner, caller_user, caller_agent, source
//	              that column
//	project       a project membership any evidence fact has (or no
//	              membership, when an evidence fact has none)
//	label_window  the record's hand-labelled label.time_window, [start, end),
//	              read in ASKED_WINDOW_TZ (undefined when it has neither
//	              bound); this one is chosen from the question, not the
//	              evidence, and can exclude evidence
//
// An arm whose filter leaves no facts at all is undefined for that record
// (arm_empty): there is nothing to ask, and a score of 0 there measures the
// store, not retrieval.
//
// Scope. `shmem ask` from a project directory filters retrieved facts to
// that project (and joined shared spaces) after recall, and asks again
// unscoped when nothing survives. Under ASKED_SCOPE=log a record takes its
// scope from the store's own retrievals log: the logged ask of the same
// question closest after asked_at; any logged fact without a project means
// the call was unscoped, otherwise the scope is the projects the logged facts
// belong to, widened by the joined shared spaces when the call was made by
// a CLI that searched them (see sharedSpacesSince). The asker is that log
// entry's caller, then ASKED_ACCOUNT.
//
// Identical twins. A labelled evidence fact can have twins: other facts in
// the as-of store with the same content (a copy pulled back from a shared
// space, say). Finding any of them gives the reader the same text, so an
// evidence fact is credited with the best outcome among itself and its
// twins: visible or in scope if any is, and the best reader, display and
// candidate rank. Its own outcome is kept under "own" when a twin improved
// it (twin_used).
//
// Orders. reader_ids are the facts that reach the reader in relevance order
// (Result.FactIDs, Recall's order). The prompt regroups them by date and
// session (qa.FormatContextNamed); reader_display_ids is that order.
// Candidates are the served recall's final ranking, before the budget cut,
// less the facts the scope filter or the prompt-echo check would drop. A
// candidate is "padded" when no index matched it and the full-scan floor put
// it in the ranking.
//
// Per-index ranks. Each candidate lists the indexes whose own ranking held
// it ("indexes": k keyword, e embedding, r recency) and whether temporal
// expansion brought it in ("expanded"). Each evidence fact carries its rank
// in each index's ranking (rank_keyword, rank_embedding, rank_recency),
// counted after the same exclusions as the candidates, so it compares with
// rank_candidates and the budget. Diagnostics only; retrieval is unchanged.

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// askedRecord is the part of a labelled record the replay reads.
type askedRecord struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	Question  string `json:"question"`
	AskedAt   string `json:"asked_at"`
	Compound  bool   `json:"compound"`
	RegexType string `json:"regex_type"`
	Label     struct {
		Templates  []string `json:"templates"`
		TimeWindow *struct {
			Start *string `json:"start"`
			End   *string `json:"end"`
		} `json:"time_window"`
		Evidence []string `json:"evidence"`
	} `json:"label"`

	askedAt time.Time
	// oracleBoost and evidenceTyped are the ASKED_USER_BOOST_ORACLE
	// decision and its count, set per record before its arms run.
	oracleBoost   bool
	evidenceTyped int
	// cutoff is the as-of time: the logged call's time (to the second)
	// under ASKED_CUTOFF=log when the call was logged, else asked_at.
	cutoff     time.Time
	cutoffFrom string
}

// askedOut is one record's replay under one arm.
type askedOut struct {
	ID      string `json:"id"`
	Arm     string `json:"arm"`
	Source  string `json:"source"`
	AskedAt string `json:"asked_at"`
	// Cutoff is the as-of time and CutoffFrom "log" or "asked_at".
	Cutoff     string   `json:"cutoff"`
	CutoffFrom string   `json:"cutoff_from"`
	Compound   bool     `json:"compound"`
	Templates  []string `json:"templates"`
	// LabelRegexType is the record's regex_type; RegexType is what Ask
	// routed the question to in this run.
	LabelRegexType string `json:"label_regex_type"`
	RegexType      string `json:"regex_type"`
	Budget         int    `json:"budget"`
	BudgetSource   string `json:"budget_source"`

	// ArmDefined is false when the arm has no value to filter on for this
	// record (nothing was asked).
	ArmDefined bool `json:"arm_defined"`
	// StoreFacts is the as-of store's size; ArmFacts the size after the
	// arm's filter (equal for baseline). ArmEmpty: the filter left no
	// facts, so the arm is undefined for this record.
	StoreFacts int  `json:"store_facts"`
	ArmFacts   int  `json:"arm_facts"`
	ArmEmpty   bool `json:"arm_empty,omitempty"`
	// WindowTZ is the zone label_window read the label in.
	WindowTZ string `json:"window_tz,omitempty"`

	Scope askedScope `json:"scope"`
	// Broadened: the scoped ask returned nothing and was asked again
	// unscoped, as the CLI does.
	Broadened bool `json:"broadened"`

	Recall         string `json:"recall"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	FullScan       bool   `json:"full_scan"`
	TimeWindow     bool   `json:"time_window"`

	ReaderIDs []string `json:"reader_ids"`
	// ReaderTokens is the estimated tokens of the facts sent, excerpts as
	// cut; ReaderExcerpted the sent facts cut to an excerpt.
	ReaderTokens     int      `json:"reader_tokens"`
	ReaderExcerpted  []string `json:"reader_excerpted,omitempty"`
	ReaderDisplayIDs []string `json:"reader_display_ids"`
	ContextDropped   int      `json:"context_dropped"`
	CandidateTotal   int      `json:"candidate_total"`
	// TrigramIndex describes the trigram candidate index's build for this
	// record (SHMEM_EXP_TRIGRAM_CAND), nil when it is off.
	TrigramIndex     *askedTrigramIndex `json:"trigram_index,omitempty"`
	CandidatesPadded int                `json:"candidates_padded"`
	Candidates       []askedCandidate   `json:"candidates"`

	Evidence []askedEvidence `json:"evidence"`

	// Logged compares the reader list with the facts the original call
	// logged (baseline only; nil when the call was not logged).
	Logged *askedLogged `json:"logged,omitempty"`

	RetrievalMs float64 `json:"retrieval_ms"`
	// KeywordMs is the served recall's keyword-index time; KeywordDepth
	// how many hits ASKED_WEIGHTED_POOL read before its cut.
	KeywordMs    float64 `json:"keyword_ms,omitempty"`
	KeywordDepth int     `json:"keyword_depth,omitempty"`
	Error        string  `json:"error,omitempty"`

	// Settings that change retrieval (unset in production runs).
	ScopeInIndex   bool    `json:"scope_in_index,omitempty"`
	FusionWeights  string  `json:"fusion_weights,omitempty"`
	UserBoost      float64 `json:"user_boost,omitempty"`
	UserBoostTypes string  `json:"user_boost_types,omitempty"`
	EmbedModel     string  `json:"embed_model,omitempty"`

	UserBoostNoTool bool    `json:"user_boost_no_tool_store,omitempty"`
	UserBoostProv   string  `json:"user_boost_provenance,omitempty"`
	Ablate          string  `json:"ablate,omitempty"`
	CandidateLimit  int     `json:"candidate_limit,omitempty"`
	WeightedPool    bool    `json:"weighted_pool,omitempty"`
	LocationPrior   float64 `json:"location_prior,omitempty"`
	AskerLocated    *bool   `json:"asker_located,omitempty"`
	BranchPriorOnly bool    `json:"branch_prior_only,omitempty"`
	ToolFactor      float64 `json:"tool_factor,omitempty"`
	FactTokenCap    int     `json:"fact_token_cap,omitempty"`
	ContextBudget   int     `json:"context_budget,omitempty"`
	ForcePrompt     string  `json:"force_prompt,omitempty"`
	GoldType        string  `json:"gold_type,omitempty"`
	GoldScope       string  `json:"gold_scope,omitempty"`
	OracleOnly      *int    `json:"oracle_only,omitempty"`
	Concise         bool    `json:"concise,omitempty"`
	StoreHasTool    *bool   `json:"store_has_tool,omitempty"`

	// ParentLink is SHMEM_EXP_PARENT_LINK's setting and ParentLinkAdmitted
	// the facts it promoted into the budget (qa.Experiment.ParentLink).
	ParentLink         string   `json:"parent_link,omitempty"`
	ParentLinkAdmitted []string `json:"parent_link_admitted,omitempty"`
	// RecencyPrior is SHMEM_EXP_RECENCY_PRIOR's setting and
	// RecencyPriorOn whether its detector took the question as one about
	// recent work or the latest state (qa.Experiment.RecencyPrior).
	RecencyPrior string `json:"recency_prior,omitempty"`
	Hybrid       string `json:"hybrid,omitempty"`
	// TrigramCand is SHMEM_EXP_TRIGRAM_CAND's setting (qa.Experiment.TrigramCand).
	TrigramCand    string `json:"trigram_cand,omitempty"`
	RecencyPriorOn *bool  `json:"recency_prior_on,omitempty"`
	// SizeLimit is SHMEM_EXP_SIZE_LIMIT's setting (qa.Experiment.SizeLimit).
	SizeLimit string `json:"size_limit,omitempty"`
	// NearDup is SHMEM_EXP_NEAR_DUP's setting and NearDupCollapsed the
	// facts it folded into a kept one (qa.Experiment.NearDup).
	NearDup          string                `json:"near_dup,omitempty"`
	NearDupCollapsed []qa.NearDupCollapsed `json:"near_dup_collapsed,omitempty"`
	// Locality is SHMEM_EXP_LOCALITY's setting and LocalityTrace what it
	// lifted into the budget (qa.Experiment.Locality).
	Locality      string            `json:"locality,omitempty"`
	LocalityTrace *qa.LocalityTrace `json:"locality_trace,omitempty"`
	LocTail       string            `json:"loc_tail,omitempty"`
	// QueryExpansion is SHMEM_EXP_QUERY_EXPANSION's setting and
	// QueryRewrites the number of rewrites searched.
	QueryExpansion string `json:"query_expansion,omitempty"`
	QueryRewrites  int    `json:"query_rewrites,omitempty"`
	// Rerank is SHMEM_EXP_RERANK's setting and RerankMs the time it took.
	Rerank        string  `json:"rerank,omitempty"`
	RerankMs      float64 `json:"rerank_ms,omitempty"`
	RerankStatsMs float64 `json:"rerank_stats_ms,omitempty"`

	// ASKED_ORACLE_FRONT and ASKED_CONTEXT_LIST (see the file comment).
	OracleFront       *int              `json:"oracle_front,omitempty"`
	OracleFrontListed *int              `json:"oracle_front_listed,omitempty"`
	ContextList       []askedListedFact `json:"context_list,omitempty"`

	// ASKED_USER_BOOST_ORACLE: the mode, whether this record kept the
	// boost, and how many of its evidence facts are person-typed.
	UserBoostOracle     string `json:"user_boost_oracle,omitempty"`
	OracleBoost         *bool  `json:"oracle_boost,omitempty"`
	EvidencePersonTyped *int   `json:"evidence_person_typed,omitempty"`

	// ASKED_RECENCY: the form, the gate, whether this record got the
	// change, and whether the detector flags its question.
	Recency     string `json:"recency,omitempty"`
	RecencyGate string `json:"recency_gate,omitempty"`
	RecencyOn   *bool  `json:"recency_on,omitempty"`
	RecentWork  *bool  `json:"recent_work,omitempty"`

	// ASKED_READER (asked_reader_test.go): the reader, its whole reply, the
	// one-line cut, the prompt sent and the evidence facts' text.
	Question     string `json:"question,omitempty"`
	Reader       string `json:"reader,omitempty"`
	Reply        string `json:"reply,omitempty"`
	Answer       string `json:"answer,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	PromptTokens int    `json:"prompt_tokens,omitempty"`
	PromptBytes  int    `json:"prompt_bytes,omitempty"`
	// CallTokens is the estimated input tokens of each reader call, in
	// order, when the reader made more than one; PromptTokens is the last.
	CallTokens []int `json:"call_tokens,omitempty"`
	// CitedIDs are the facts the reply cites, in the order of its
	// renumbered markers (Result.Citations), so a citation maps to a fact.
	CitedIDs       []string        `json:"cited_ids,omitempty"`
	PromptTemplate string          `json:"prompt_template,omitempty"`
	PromptFile     string          `json:"prompt_file,omitempty"`
	EvidenceFacts  []askedFactText `json:"evidence_facts,omitempty"`
}

// askedRecencyLabel is the label template the ASKED_RECENCY_GATE=label
// upper bound reads.
const askedRecencyLabel = "recent-activity"

// askedRecency reads ASKED_RECENCY into the experiment fields it sets
// ("" when unset).
func askedRecency(t *testing.T) (mode string, halfLife time.Duration, name string) {
	switch v := os.Getenv("ASKED_RECENCY"); v {
	case "":
		return "", 0, ""
	case "lift-1d":
		return qa.RecencyLift, 24 * time.Hour, v
	case "lift-7d":
		return qa.RecencyLift, 7 * 24 * time.Hour, v
	case qa.RecencyExpand, qa.RecencyExpandTopic, qa.RecencyExpandPartial, qa.RecencyExpandTopicPartial, qa.RecencyTopic:
		return v, 0, v
	default:
		t.Fatalf("ASKED_RECENCY=%q: want lift-1d, lift-7d, expand, expand-topic, expand-partial, expand-topic-partial, topic or unset", v)
	}
	return "", 0, ""
}

// askedListedFact is one fact of the list the context budget filled.
type askedListedFact struct {
	ID     string `json:"id"`
	Tokens int    `json:"tokens"`
}

// askedJSONMap reads a JSON object file named by an environment variable
// (nil when the variable is unset).
func askedJSONMap[V any](env string) (map[string]V, error) {
	p := os.Getenv(env)
	if p == "" {
		return nil, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var m map[string]V
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

var askedGoldTypes = sync.OnceValues(func() (map[string]string, error) { return askedJSONMap[string]("ASKED_GOLD_TYPES") })

// askedAskerLocation reads ASKED_ASKER_LOCATION once: per record id, the
// asking turn's working folder and git branch (nil when unset).
var askedAskerLocation = sync.OnceValues(func() (map[string]db.LocationPrior, error) {
	return askedJSONMap[db.LocationPrior]("ASKED_ASKER_LOCATION")
})

var askedOracleOnly = sync.OnceValues(func() (map[string][]string, error) { return askedJSONMap[[]string]("ASKED_ORACLE_ONLY") })

// askedOracleFront reads ASKED_ORACLE_FRONT once (nil when unset).
var askedOracleFront = sync.OnceValues(func() (map[string][]string, error) {
	p := os.Getenv("ASKED_ORACLE_FRONT")
	if p == "" {
		return nil, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var m map[string][]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
})

type askedCandidate struct {
	ID       string  `json:"id"`
	Score    float64 `json:"score"`
	Padded   bool    `json:"padded,omitempty"`
	Indexes  string  `json:"indexes,omitempty"`
	Expanded bool    `json:"expanded,omitempty"`
}

// askedEvidence is where one evidence fact landed, credited with the best
// outcome among it and its identical twins (see the file comment).
type askedEvidence struct {
	ID string `json:"id"`
	askedOutcome
	// Twins are the fact's identical-content twins in the as-of store;
	// TwinUsed is set when one of them improved the outcome, and Own then
	// holds the fact's own outcome.
	Twins    []string      `json:"twins,omitempty"`
	TwinUsed bool          `json:"twin_used,omitempty"`
	Own      *askedOutcome `json:"own,omitempty"`
	// Excerpt is set when the copy of the fact the reader got (its own,
	// or the twin credited) was cut to an excerpt.
	Excerpt *askedExcerpt `json:"excerpt,omitempty"`
}

// askedExcerpt is a rough check of what slicing kept of one evidence fact:
// Shared counts the question's keyword tokens (llm.FilterQueryTokens) the
// whole fact contains, Kept how many of those the excerpt still contains.
type askedExcerpt struct {
	ID     string `json:"id"`
	Shared int    `json:"shared"`
	Kept   int    `json:"kept"`
}

// askedOutcome is where one fact landed. Ranks are 1-based, nil when
// absent. Visible: the fact is in the (arm's) store; InScope: the scope
// filter keeps it.
type askedOutcome struct {
	Visible           bool `json:"visible"`
	InScope           bool `json:"in_scope"`
	RankReader        *int `json:"rank_reader"`
	RankReaderDisplay *int `json:"rank_reader_display"`
	RankCandidates    *int `json:"rank_candidates"`
	Padded            bool `json:"padded,omitempty"`
	// Ranks in each index's own ranking, after the candidates' exclusions
	// (nil when the index did not hold the fact or did not run), and
	// whether temporal expansion added the fact.
	RankKeyword   *int `json:"rank_keyword,omitempty"`
	RankEmbedding *int `json:"rank_embedding,omitempty"`
	RankRecency   *int `json:"rank_recency,omitempty"`
	Expanded      bool `json:"expanded,omitempty"`
}

type askedLogged struct {
	At           string `json:"at"`
	Facts        int    `json:"facts"`
	Present      int    `json:"present"` // logged facts still in the store
	InReader     int    `json:"in_reader"`
	ReaderLogged int    `json:"reader_logged"` // reader facts the log has
}

// askedScope is a record's project scope.
type askedScope struct {
	Mode     string   `json:"mode"` // "log", "default", "global" or "fixed"
	Global   bool     `json:"global"`
	Projects []string `json:"projects,omitempty"`
	// SharedSpaces: the call was made after its CLI began searching joined
	// shared spaces, so Projects includes every space with facts at the
	// cutoff; SpacesAdded are those the logged facts did not name.
	SharedSpaces bool     `json:"shared_spaces,omitempty"`
	SpacesAdded  []string `json:"spaces_added,omitempty"`
}

// askedLogEntry is one logged ask: its time, caller and facts in order.
type askedLogEntry struct {
	at     time.Time
	caller string
	facts  []string
}

func TestAskedReplay(t *testing.T) {
	source := os.Getenv("ASKED_SOURCE")
	if source == "" {
		t.Skip("ASKED_SOURCE not set")
	}
	dataset, storePath, outPath := os.Getenv("ASKED_DATASET"), os.Getenv("ASKED_STORE"), os.Getenv("ASKED_OUTPUT")
	if dataset == "" || storePath == "" || outPath == "" {
		t.Fatal("ASKED_DATASET, ASKED_STORE and ASKED_OUTPUT are required")
	}
	arms := strings.Split(envOr("ASKED_ARMS", "baseline"), ",")
	for _, a := range arms {
		if _, err := parseAskedArm(a); err != nil {
			t.Fatal(err)
		}
	}
	nCand := 500
	if v := os.Getenv("ASKED_CANDIDATES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			t.Fatalf("ASKED_CANDIDATES=%q", v)
		}
		nCand = n
	}
	if _, err := askedWindowZone(); err != nil {
		t.Fatal(err)
	}
	oracle := os.Getenv("ASKED_USER_BOOST_ORACLE")
	switch oracle {
	case "", "half", "any":
	default:
		t.Fatalf("ASKED_USER_BOOST_ORACLE=%q: want half, any or unset", oracle)
	}
	if oracle != "" && os.Getenv("ASKED_USER_BOOST") != "" {
		t.Fatal("ASKED_USER_BOOST_ORACLE sets the boost per record; unset ASKED_USER_BOOST")
	}
	oracleOn := 0
	// The usage meter goes in before the reader's client is built.
	finishUsage := func(int) {}
	if v := os.Getenv("ASKED_READER"); v != "" && v != "stub" && !stubLLMOn() {
		finishUsage = installUsageMeter(t, "asked-"+source)
	}
	reader := askedReaderFromEnv(t)
	recs := loadAskedRecords(t, dataset, source)
	t.Logf("%d records from source %s", len(recs), source)

	work := os.Getenv("ASKED_WORKDIR")
	if work == "" {
		var err error
		if work, err = os.MkdirTemp("", "shmem-asked-"); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(work)
	}
	base := filepath.Join(work, "asof")
	baseFile := filepath.Join(base, "facts", "shmem.db")
	if err := copyStoreFile(storePath, baseFile); err != nil {
		t.Fatal(err)
	}
	logged := loadAskLog(t, baseFile)
	spacesSince := sharedSpacesSince(t, baseFile, logged)

	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)

	cutoffMode := envOr("ASKED_CUTOFF", "log")
	if cutoffMode != "log" && cutoffMode != "minute" {
		t.Fatalf("ASKED_CUTOFF=%q: want log or minute", cutoffMode)
	}
	entries := map[string]*askedLogEntry{}
	for i := range recs {
		e := logged.find(recs[i].Question, recs[i].askedAt)
		entries[recs[i].ID] = e
		recs[i].cutoff, recs[i].cutoffFrom = recs[i].askedAt, "asked_at"
		if cutoffMode == "log" && e != nil {
			recs[i].cutoff, recs[i].cutoffFrom = e.at, "log"
		}
	}
	// Latest cutoff first, so each cutoff only deletes more.
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].cutoff.After(recs[j].cutoff) })
	if model := os.Getenv("SHMEM_EMBED_MODEL"); model != "" && len(recs) > 0 {
		embedAsOf(t, base, baseFile, recs[0].cutoff, model)
	}
	start := time.Now()
	for i, rec := range recs {
		if err := asOf(baseFile, rec.cutoff); err != nil {
			t.Fatalf("%s: as-of cutoff: %v", rec.ID, err)
		}
		entry := entries[rec.ID]
		scope := askedScopeFor(t, baseFile, entry, spacesSince)
		twins := evidenceTwins(t, baseFile, rec.Label.Evidence)
		if oracle != "" {
			rec.evidenceTyped = evidencePersonTyped(t, baseFile, rec.Label.Evidence)
			n := len(rec.Label.Evidence)
			rec.oracleBoost = rec.evidenceTyped >= 1 && (oracle == "any" || 2*rec.evidenceTyped >= n)
			if rec.oracleBoost {
				oracleOn++
			}
		}
		asker := []string{}
		if entry != nil {
			asker = append(asker, entry.caller)
		}
		if a := os.Getenv("ASKED_ACCOUNT"); a != "" {
			asker = append(asker, a)
		}
		for _, armName := range arms {
			arm, _ := parseAskedArm(armName)
			o := askedOut{
				ID: rec.ID, Arm: armName, Source: rec.Source, AskedAt: rec.AskedAt,
				Cutoff: rec.cutoff.Format(time.RFC3339), CutoffFrom: rec.cutoffFrom,
				Compound: rec.Compound, Templates: rec.Label.Templates, LabelRegexType: rec.RegexType,
				Scope: scope, ReaderIDs: []string{}, ReaderDisplayIDs: []string{}, Candidates: []askedCandidate{},
			}
			if arm.kind == "label_window" {
				o.WindowTZ = envOr("ASKED_WINDOW_TZ", "UTC")
			}
			o.StoreFacts = countFacts(t, baseFile)
			dir := base
			if arm.kind != "baseline" {
				dir = filepath.Join(work, "arm")
				armFile := filepath.Join(dir, "facts", "shmem.db")
				defined, err := buildArmStore(baseFile, armFile, arm, rec)
				if err != nil {
					t.Fatalf("%s %s: %v", rec.ID, armName, err)
				}
				if defined && countFacts(t, armFile) == 0 {
					// Nothing left to ask: undefined, not a miss.
					defined, o.ArmEmpty = false, true
				}
				if !defined {
					o.Evidence = []askedEvidence{}
					if err := enc.Encode(o); err != nil {
						t.Fatal(err)
					}
					continue
				}
			}
			o.ArmDefined = true
			askedRun(t, dir, rec, scope, asker, nCand, twins, reader, &o)
			if arm.kind == "baseline" && entry != nil {
				o.Logged = compareLogged(t, baseFile, entry, o.ReaderIDs)
			}
			if err := enc.Encode(o); err != nil {
				t.Fatal(err)
			}
		}
		if (i+1)%10 == 0 {
			t.Logf("%d/%d records, %s", i+1, len(recs), time.Since(start).Round(time.Second))
		}
	}
	if oracle != "" {
		t.Logf("user boost oracle %s: boost kept for %d of %d records", oracle, oracleOn, len(recs))
	}
	t.Logf("wrote %s (%d records x %d arms) in %s", outPath, len(recs), len(arms), time.Since(start).Round(time.Second))
	finishUsage(len(recs) * len(arms))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// loadAskedRecords reads the decided, evidence-labelled records of source,
// applying ASKED_IDS and ASKED_LIMIT.
func loadAskedRecords(t *testing.T, path, source string) []askedRecord {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var keep map[string]bool
	if p := os.Getenv("ASKED_IDS"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		keep = map[string]bool{}
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				keep[l] = true
			}
		}
	}
	limit := 0
	if v := os.Getenv("ASKED_LIMIT"); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	var recs []askedRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var r askedRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("dataset: %v", err)
		}
		if r.Source != source || (r.Status != "approved" && r.Status != "corrected") || len(r.Label.Evidence) == 0 {
			continue
		}
		if keep != nil && !keep[r.ID] {
			continue
		}
		r.askedAt, err = time.Parse("2006-01-02 15:04", r.AskedAt)
		if err != nil && os.Getenv("ASKED_AT_SECONDS") == "1" {
			r.askedAt, err = time.Parse("2006-01-02 15:04:05", r.AskedAt)
		}
		if err != nil {
			t.Fatalf("%s: asked_at %q: %v", r.ID, r.AskedAt, err)
		}
		recs = append(recs, r)
		if limit > 0 && len(recs) == limit {
			break
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return recs
}

// copyStoreFile copies a SQLite file and its WAL, if any, reading only.
func copyStoreFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	for _, suf := range []string{"", "-wal"} {
		in, err := os.Open(src + suf)
		if err != nil {
			if suf != "" && os.IsNotExist(err) {
				os.Remove(dst + suf)
				continue
			}
			return err
		}
		o, err := os.Create(dst + suf)
		if err != nil {
			in.Close()
			return err
		}
		_, err = io.Copy(o, in)
		in.Close()
		if cerr := o.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	os.Remove(dst + "-shm")
	return nil
}

func openRaw(path string) (*sql.DB, error) {
	return sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
}

// execAll runs statements on the SQLite file at path, then checkpoints it so
// the file can be copied whole.
func execAll(path string, stmts ...func(*sql.Tx) error) error {
	conn, err := openRaw(path)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	for _, s := range stmts {
		if err := s(tx); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

func execStmt(q string, args ...any) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(q, args...)
		return err
	}
}

// asOf deletes the facts not yet written, or stamped later, at cutoff.
func asOf(path string, cutoff time.Time) error {
	created := cutoff.UTC().Format("2006-01-02 15:04:05")
	return execAll(path,
		execStmt(`DELETE FROM facts WHERE created_at >= ?`, created),
		execStmt(`DELETE FROM facts WHERE rowid IN (SELECT rid FROM fact_times WHERE ts_ms > ?)`, cutoff.UnixMilli()),
	)
}

func countFacts(t *testing.T, path string) int {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM facts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// askedArm is a parsed arm name.
type askedArm struct {
	kind string        // baseline, session, time, owner, caller_user, caller_agent, source, project, label_window
	pad  time.Duration // time arm margin
}

func parseAskedArm(s string) (askedArm, error) {
	switch s {
	case "baseline", "session", "owner", "caller_user", "caller_agent", "source", "project", "label_window":
		return askedArm{kind: s}, nil
	}
	if d, ok := strings.CutPrefix(s, "time:"); ok {
		pad, err := time.ParseDuration(d)
		if err == nil && pad >= 0 {
			return askedArm{kind: "time", pad: pad}, nil
		}
	}
	return askedArm{}, fmt.Errorf("arm %q: want baseline, session, time:<duration>, owner, caller_user, caller_agent, source, project or label_window", s)
}

// buildArmStore copies the as-of store to dst and deletes the facts the
// arm's filter leaves out. It reports false, building nothing, when the arm
// has no value to filter on for rec.
func buildArmStore(src, dst string, arm askedArm, rec askedRecord) (bool, error) {
	cond, args, ok, err := armCondition(src, arm, rec)
	if err != nil || !ok {
		return ok, err
	}
	if err := copyStoreFile(src, dst); err != nil {
		return false, err
	}
	return true, execAll(dst, execStmt(`DELETE FROM facts WHERE NOT coalesce(`+cond+`, 0)`, args...))
}

// armCondition is the SQL condition a fact must meet to stay in the arm's
// store, from the evidence facts' values in the as-of store at src.
func armCondition(src string, arm askedArm, rec askedRecord) (string, []any, bool, error) {
	if arm.kind == "label_window" {
		tw := rec.Label.TimeWindow
		if tw == nil || (tw.Start == nil && tw.End == nil) {
			return "", nil, false, nil
		}
		var conds []string
		var args []any
		for _, b := range []struct {
			v  *string
			op string
		}{{tw.Start, ">="}, {tw.End, "<"}} {
			if b.v == nil {
				continue
			}
			loc, err := askedWindowZone()
			if err != nil {
				return "", nil, false, err
			}
			ts, err := time.ParseInLocation("2006-01-02T15:04", *b.v, loc)
			if err != nil {
				return "", nil, false, fmt.Errorf("time_window %q: %v", *b.v, err)
			}
			conds = append(conds, "ts_ms "+b.op+" ?")
			args = append(args, ts.UnixMilli())
		}
		return `rowid IN (SELECT rid FROM fact_times WHERE ` + strings.Join(conds, " AND ") + `)`, args, true, nil
	}

	conn, err := openRaw(src)
	if err != nil {
		return "", nil, false, err
	}
	defer conn.Close()
	ev := make([]any, len(rec.Label.Evidence))
	for i, id := range rec.Label.Evidence {
		ev[i] = id
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ev)), ",") + ")"
	values := func(q string) ([]any, bool, error) {
		rows, err := conn.Query(q, ev...)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		var out []any
		null := false
		seen := map[string]bool{}
		for rows.Next() {
			var v sql.NullString
			if err := rows.Scan(&v); err != nil {
				return nil, false, err
			}
			if !v.Valid {
				null = true
				continue
			}
			if !seen[v.String] {
				seen[v.String] = true
				out = append(out, v.String)
			}
		}
		return out, null, rows.Err()
	}
	placeholders := func(n int) string { return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")" }

	switch arm.kind {
	case "owner", "caller_user", "caller_agent", "source":
		col := map[string]string{"owner": "owner_user"}[arm.kind]
		if col == "" {
			col = arm.kind
		}
		vals, _, err := values(`SELECT ` + col + ` FROM facts WHERE id IN ` + in)
		if err != nil || len(vals) == 0 {
			return "", nil, false, err
		}
		return col + ` IN ` + placeholders(len(vals)), vals, true, nil
	case "session":
		vals, _, err := values(`SELECT json_extract(metadata, '$.session_id') FROM facts WHERE id IN ` + in)
		if err != nil || len(vals) == 0 {
			return "", nil, false, err
		}
		return `json_extract(metadata, '$.session_id') IN ` + placeholders(len(vals)), vals, true, nil
	case "project":
		vals, _, err := values(`SELECT m.project FROM memberships m WHERE m.fact_id IN ` + in)
		if err != nil {
			return "", nil, false, err
		}
		none, _, err := values(`SELECT f.id FROM facts f WHERE f.id IN ` + in + ` AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.fact_id = f.id)`)
		if err != nil {
			return "", nil, false, err
		}
		var conds []string
		if len(vals) > 0 {
			conds = append(conds, `id IN (SELECT fact_id FROM memberships WHERE project IN `+placeholders(len(vals))+`)`)
		}
		if len(none) > 0 {
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM memberships m WHERE m.fact_id = facts.id)`)
		}
		if len(conds) == 0 {
			return "", nil, false, nil
		}
		return "(" + strings.Join(conds, " OR ") + ")", vals, true, nil
	case "time":
		var lo, hi sql.NullInt64
		err := conn.QueryRow(`SELECT min(ts_ms), max(ts_ms) FROM fact_times WHERE rid IN (SELECT rowid FROM facts WHERE id IN `+in+`)`, ev...).Scan(&lo, &hi)
		if err != nil || !lo.Valid {
			return "", nil, false, err
		}
		pad := arm.pad.Milliseconds()
		return `rowid IN (SELECT rid FROM fact_times WHERE ts_ms BETWEEN ? AND ?)`, []any{lo.Int64 - pad, hi.Int64 + pad}, true, nil
	}
	return "", nil, false, fmt.Errorf("arm %q", arm.kind)
}

// askedWindowZone is the zone label windows are read in (ASKED_WINDOW_TZ,
// default UTC).
func askedWindowZone() (*time.Location, error) {
	name := envOr("ASKED_WINDOW_TZ", "UTC")
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("ASKED_WINDOW_TZ=%q: %v", name, err)
	}
	return loc, nil
}

// askLog is the store's log of past asks, by question.
type askLog map[string][]askedLogEntry

// loadAskLog reads the store's retrievals log of ask calls: one entry per
// (question, time, caller), facts in logged order.
func loadAskLog(t *testing.T, path string) askLog {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT query_string, timestamp, caller_user, fact_id FROM retrievals
		WHERE event_type = 'ask' AND query_string IS NOT NULL ORDER BY id`)
	if err != nil {
		// A store without the log: every record takes the default scope.
		t.Logf("no ask log (%v); every record takes ASKED_DEFAULT_SCOPE", err)
		return askLog{}
	}
	defer rows.Close()
	log := askLog{}
	for rows.Next() {
		var q, ts, caller, id string
		if err := rows.Scan(&q, &ts, &caller, &id); err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse("2006-01-02 15:04:05", ts)
		if err != nil {
			continue
		}
		es := log[q]
		if n := len(es); n > 0 && es[n-1].at.Equal(at) && es[n-1].caller == caller {
			es[n-1].facts = append(es[n-1].facts, id)
		} else {
			es = append(es, askedLogEntry{at: at, caller: caller, facts: []string{id}})
		}
		log[q] = es
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return log
}

// find returns the logged ask of question nearest after askedAt (within
// ten minutes; asked_at is truncated to the minute), or nil.
func (l askLog) find(question string, askedAt time.Time) *askedLogEntry {
	var best *askedLogEntry
	for i, e := range l[question] {
		d := e.at.Sub(askedAt)
		if d < 0 || d > 10*time.Minute {
			continue
		}
		if best == nil || e.at.Before(best.at) {
			best = &l[question][i]
		}
	}
	return best
}

// sharedSpacesCommit is when the CLI change that added joined shared spaces
// to the implicit project scope was committed (core commit 4c01be5); no
// call before it searched them.
var sharedSpacesCommit = time.Date(2026, 10, 27, 23, 7, 35, 0, time.UTC)

// sharedSpacesSince returns, per logged caller, the time from which that
// caller's CLI is taken to search joined shared spaces under its implicit
// project scope.
//
// Older CLIs scoped an ask from a project directory to that project alone;
// newer ones also search every shared space the store mirrors (an
// "owner/name" membership). The log does not record the version, so the
// change is read from what calls sent: a fact whose only memberships are
// shared spaces can reach a scoped call only through the wider scope.
// Unscoped calls can send such facts too, so a call counts only when it
// looks scoped: no project-less fact, and one project that every fact
// outside the spaces belongs to. A caller's first such call at or after
// sharedSpacesCommit marks its upgrade, and every later call by the same
// caller counts as upgraded too, since one machine's CLI does not move
// back. Calls before that mark keep the project-only scope.
//
// Limits: a call made after the upgrade but before the caller's first
// space-only fact is treated as old (the gap runs from the upgrade to the
// first such fact); the rule assumes one CLI per caller stamp and no
// downgrade; a call run with an explicit project flag, which keeps the
// scope exact, is widened all the same; an unscoped call after the commit
// that happened to look scoped would set the mark early. Later CLI changes
// to the implicit scope (leaving share-event records out, adding teammates'
// facts in one's own shared projects) are not modelled.
func sharedSpacesSince(t *testing.T, path string, log askLog) map[string]time.Time {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	present := map[string]bool{}
	rows, err := conn.Query(`SELECT id FROM facts`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		rows.Scan(&id)
		present[id] = true
	}
	rows.Close()
	// Per fact: has a membership at all, and its projects that are not
	// spaces.
	member, local := map[string]bool{}, map[string][]string{}
	rows, err = conn.Query(`SELECT fact_id, project FROM memberships`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, p string
		rows.Scan(&id, &p)
		member[id] = true
		if !strings.Contains(p, "/") {
			local[id] = append(local[id], p)
		}
	}
	rows.Close()
	since := map[string]time.Time{}
	for _, es := range log {
		for _, e := range es {
			if e.at.Before(sharedSpacesCommit) {
				continue
			}
			spaceOnly, unscoped := false, false
			var common map[string]bool // projects every non-space fact is in
			for _, id := range e.facts {
				if !present[id] {
					continue
				}
				switch {
				case !member[id]:
					unscoped = true
				case len(local[id]) == 0:
					spaceOnly = true
				default:
					next := map[string]bool{}
					for _, p := range local[id] {
						if common == nil || common[p] {
							next[p] = true
						}
					}
					common = next
				}
			}
			if spaceOnly && !unscoped && (common == nil || len(common) > 0) {
				if at, ok := since[e.caller]; !ok || e.at.Before(at) {
					since[e.caller] = e.at
				}
			}
		}
	}
	return since
}

// askedScopeFor decides a record's project scope (see the file comment).
func askedScopeFor(t *testing.T, path string, entry *askedLogEntry, spacesSince map[string]time.Time) askedScope {
	t.Helper()
	parse := func(mode, v string) askedScope {
		if v == "" || v == "global" {
			return askedScope{Mode: mode, Global: true}
		}
		return askedScope{Mode: mode, Projects: strings.Split(v, ",")}
	}
	switch v := envOr("ASKED_SCOPE", "log"); v {
	case "log":
	case "global":
		return askedScope{Mode: "global", Global: true}
	default:
		return parse("fixed", v)
	}
	if entry == nil {
		return parse("default", os.Getenv("ASKED_DEFAULT_SCOPE"))
	}
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Projects of each logged fact still in the store (memberships are
	// kept for facts the as-of cut deleted, so read them directly).
	var single []string
	var multi [][]string
	present := 0
	for _, id := range entry.facts {
		rows, err := conn.Query(`SELECT project FROM memberships WHERE fact_id = ? ORDER BY project`, id)
		if err != nil {
			t.Fatal(err)
		}
		var ps []string
		for rows.Next() {
			var p string
			rows.Scan(&p)
			ps = append(ps, p)
		}
		rows.Close()
		if len(ps) == 0 {
			// No membership: an unscoped call, if the fact exists at all
			// (a fact deleted since then tells nothing).
			var n int
			conn.QueryRow(`SELECT count(*) FROM facts WHERE id = ?`, id).Scan(&n)
			if n > 0 {
				return askedScope{Mode: "log", Global: true}
			}
			continue
		}
		present++
		if len(ps) == 1 {
			single = append(single, ps[0])
		} else {
			multi = append(multi, ps)
		}
	}
	if present == 0 {
		return parse("default", os.Getenv("ASKED_DEFAULT_SCOPE"))
	}
	set := map[string]bool{}
	for _, p := range single {
		set[p] = true
	}
	for _, ps := range multi {
		covered := false
		for _, p := range ps {
			covered = covered || set[p]
		}
		if !covered {
			for _, p := range ps {
				set[p] = true
			}
		}
	}
	sc := askedScope{Mode: "log"}
	if at, ok := spacesSince[entry.caller]; ok && !entry.at.Before(at) {
		// The CLI searched every shared space the store mirrored. Those
		// with no fact before the cutoff add nothing, so list the spaces
		// that hold one.
		sc.SharedSpaces = true
		rows, err := conn.Query(`SELECT DISTINCT m.project FROM memberships m JOIN facts f ON f.id = m.fact_id
			WHERE m.project LIKE '%/%' ORDER BY m.project`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var p string
			rows.Scan(&p)
			if !set[p] {
				set[p] = true
				sc.SpacesAdded = append(sc.SpacesAdded, p)
			}
		}
		rows.Close()
	}
	sc.Projects = make([]string, 0, len(set))
	for p := range set {
		sc.Projects = append(sc.Projects, p)
	}
	sort.Strings(sc.Projects)
	return sc
}

// evidencePersonTyped counts the evidence facts that are user turns a
// person typed (db.PersonTyped), read from the store at path. A fact the
// store does not hold counts as not person-typed.
func evidencePersonTyped(t *testing.T, path string, evidence []string) int {
	t.Helper()
	if len(evidence) == 0 {
		return 0
	}
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	args := make([]any, len(evidence))
	for i, id := range evidence {
		args[i] = id
	}
	rows, err := conn.Query(`SELECT source, content FROM facts WHERE id IN (?`+strings.Repeat(",?", len(evidence)-1)+`)`, args...)
	if err != nil {
		t.Fatalf("evidence sources: %v", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var source, content string
		if err := rows.Scan(&source, &content); err != nil {
			t.Fatal(err)
		}
		if db.PersonTyped(types.Source(source), content) {
			n++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n
}

// evidenceTwins maps each evidence fact to the other facts in the store at
// path with exactly the same content.
func evidenceTwins(t *testing.T, path string, evidence []string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	if len(evidence) == 0 {
		return out
	}
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	args := make([]any, len(evidence))
	for i, id := range evidence {
		args[i] = id
	}
	rows, err := conn.Query(`SELECT e.id, f.id FROM facts e JOIN facts f ON f.content = e.content AND f.id <> e.id
		WHERE e.id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`) ORDER BY e.id, f.id`, args...)
	if err != nil {
		t.Fatalf("evidence twins: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e, f string
		if err := rows.Scan(&e, &f); err != nil {
			t.Fatal(err)
		}
		out[e] = append(out[e], f)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// bestOutcome merges the outcomes of a fact and its twins: visible and in
// scope if any is, the best reader and display ranks, and the best
// unpadded candidate rank (a padded one only when none is unpadded).
func bestOutcome(outs []askedOutcome) askedOutcome {
	var b askedOutcome
	minPtr := func(a, c *int) *int {
		if a == nil || (c != nil && *c < *a) {
			return c
		}
		return a
	}
	var unpadded, padded *int
	for _, o := range outs {
		b.Visible = b.Visible || o.Visible
		b.InScope = b.InScope || o.InScope
		b.RankReader = minPtr(b.RankReader, o.RankReader)
		b.RankReaderDisplay = minPtr(b.RankReaderDisplay, o.RankReaderDisplay)
		b.RankKeyword = minPtr(b.RankKeyword, o.RankKeyword)
		b.RankEmbedding = minPtr(b.RankEmbedding, o.RankEmbedding)
		b.RankRecency = minPtr(b.RankRecency, o.RankRecency)
		b.Expanded = b.Expanded || o.Expanded
		if o.Padded {
			padded = minPtr(padded, o.RankCandidates)
		} else {
			unpadded = minPtr(unpadded, o.RankCandidates)
		}
	}
	if unpadded != nil {
		b.RankCandidates = unpadded
	} else if padded != nil {
		b.RankCandidates, b.Padded = padded, true
	}
	return b
}

func sameOutcome(a, b askedOutcome) bool {
	eq := func(x, y *int) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	return a.Visible == b.Visible && a.InScope == b.InScope && a.Padded == b.Padded &&
		eq(a.RankReader, b.RankReader) && eq(a.RankReaderDisplay, b.RankReaderDisplay) && eq(a.RankCandidates, b.RankCandidates)
}

// compareLogged counts the overlap between the reader list and the logged
// call's facts.
func compareLogged(t *testing.T, path string, e *askedLogEntry, reader []string) *askedLogged {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	inReader := map[string]bool{}
	for _, id := range reader {
		inReader[id] = true
	}
	logged := map[string]bool{}
	o := &askedLogged{At: e.at.Format(time.RFC3339), Facts: len(e.facts)}
	for _, id := range e.facts {
		logged[id] = true
		var n int
		conn.QueryRow(`SELECT count(*) FROM facts WHERE id = ?`, id).Scan(&n)
		if n > 0 {
			o.Present++
		}
		if inReader[id] {
			o.InReader++
		}
	}
	for _, id := range reader {
		if logged[id] {
			o.ReaderLogged++
		}
	}
	return o
}

// askedRun asks rec's question against the store at dir and fills o.
func askedRun(t *testing.T, dir string, rec askedRecord, scope askedScope, asker []string, nCand int, twins map[string][]string, reader *askedReaderSetup, o *askedOut) {
	t.Helper()
	mdb, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("%s: open store: %v", rec.ID, err)
	}
	defer mdb.Close()
	o.ArmFacts, _ = mdb.Len()
	var answerer llm.LLM = replayReader{llm.NewMockLLM()}
	var recReader *askedPromptReader
	var promptLabel string
	if reader != nil {
		recReader, promptLabel = reader.forRecord(rec)
		answerer = recReader
	}
	p, err := qa.NewPipeline(mdb, answerer)
	if err != nil {
		t.Fatal(err)
	}

	var allowed map[types.FactID]bool
	var filter qa.FactFilter
	if !scope.Global {
		allowed, err = mdb.Store.FactIDsInProjects(scope.Projects)
		if err != nil {
			t.Fatalf("%s: scope: %v", rec.ID, err)
		}
		filter = func(f types.Fact) bool { return allowed[f.ID] }
	}
	o.EmbedModel = os.Getenv("SHMEM_EMBED_MODEL")
	scopeInIndex := os.Getenv("ASKED_SCOPE_IN_INDEX") == "1"
	o.ScopeInIndex = scopeInIndex
	fusionWeights := os.Getenv("ASKED_FUSION_WEIGHTS")
	switch fusionWeights {
	case "", db.FusionWeightsLists, db.FusionWeightsFused:
	default:
		t.Fatalf("ASKED_FUSION_WEIGHTS=%q: want lists, fused or unset", fusionWeights)
	}
	o.FusionWeights = fusionWeights
	var userBoost float64
	if v := os.Getenv("ASKED_USER_BOOST"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			t.Fatalf("ASKED_USER_BOOST=%q: want a factor > 0", v)
		}
		userBoost = f
	}
	if oracle := os.Getenv("ASKED_USER_BOOST_ORACLE"); oracle != "" {
		on, typed := rec.oracleBoost, rec.evidenceTyped
		o.UserBoostOracle, o.OracleBoost, o.EvidencePersonTyped = oracle, &on, &typed
		if !on {
			userBoost = 1
		}
	}
	o.UserBoost = userBoost
	var userBoostTypes []qa.QuestionType
	if v := os.Getenv("ASKED_USER_BOOST_TYPES"); v != "" {
		if userBoostTypes, err = qa.ParseQuestionTypes(v); err != nil {
			t.Fatalf("ASKED_USER_BOOST_TYPES=%q: %v", v, err)
		}
		o.UserBoostTypes = v
	}
	switch v := os.Getenv("ASKED_USER_BOOST_NO_TOOL_STORE"); v {
	case "":
	case "1":
		o.UserBoostNoTool = true
	default:
		t.Fatalf("ASKED_USER_BOOST_NO_TOOL_STORE=%q: want 1 or unset", v)
	}
	switch v := os.Getenv("ASKED_USER_BOOST_PROVENANCE"); v {
	case "", db.UserBoostPerson, db.UserBoostAgentMessage:
		o.UserBoostProv = v
	default:
		t.Fatalf("ASKED_USER_BOOST_PROVENANCE=%q: want %s, %s or unset", v, db.UserBoostPerson, db.UserBoostAgentMessage)
	}
	if v := os.Getenv("ASKED_ABLATE"); v != "" {
		if err := (&qa.Experiment{}).Ablate(v); err != nil {
			t.Fatalf("ASKED_ABLATE=%q: %v", v, err)
		}
		o.Ablate = v
	}
	if v := os.Getenv("ASKED_CANDIDATE_LIMIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("ASKED_CANDIDATE_LIMIT=%q: want a count > 0", v)
		}
		o.CandidateLimit = n
	}
	switch v := os.Getenv("ASKED_WEIGHTED_POOL"); v {
	case "":
	case "1":
		o.WeightedPool = true
	default:
		t.Fatalf("ASKED_WEIGHTED_POOL=%q: want 1 or unset", v)
	}
	if v := os.Getenv("ASKED_TOOL_FACTOR"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 || f > 1 {
			t.Fatalf("ASKED_TOOL_FACTOR=%q: want a factor in (0, 1]", v)
		}
		o.ToolFactor = f
	}
	if v := os.Getenv("ASKED_FACT_CAP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("ASKED_FACT_CAP=%q: want a token count > 0", v)
		}
		o.FactTokenCap = n
	}
	if v := os.Getenv("ASKED_CONTEXT_BUDGET"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("ASKED_CONTEXT_BUDGET=%q: want a token count > 0", v)
		}
		o.ContextBudget = n
	}
	// SHMEM_EXP_LOCATION_PRIOR (a strength > 0) turns on the location
	// prior; the asker's folder and branch come from ASKED_ASKER_LOCATION,
	// as production would take them from the caller.
	// SHMEM_EXP_BRANCH_PRIOR (a strength > 0) is the branch-only variant:
	// no repository-level boost, task branches only. Set one of the two.
	var location *db.LocationPrior
	locEnv, branchOnly := "SHMEM_EXP_LOCATION_PRIOR", false
	if os.Getenv("SHMEM_EXP_BRANCH_PRIOR") != "" {
		if os.Getenv(locEnv) != "" {
			t.Fatalf("set SHMEM_EXP_LOCATION_PRIOR or SHMEM_EXP_BRANCH_PRIOR, not both")
		}
		locEnv, branchOnly = "SHMEM_EXP_BRANCH_PRIOR", true
	}
	if v := os.Getenv(locEnv); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			t.Fatalf("%s=%q: want a strength > 0", locEnv, v)
		}
		locs, err := askedAskerLocation()
		if err != nil || locs == nil {
			t.Fatalf("%s needs ASKED_ASKER_LOCATION: %v", locEnv, err)
		}
		o.LocationPrior, o.BranchPriorOnly = f, branchOnly
		l, ok := locs[rec.ID]
		ok = ok && l.Cwd != ""
		o.AskerLocated = &ok
		if ok {
			location = &db.LocationPrior{Cwd: l.Cwd, Branch: l.Branch, Strength: f, BranchOnly: branchOnly}
		}
	}
	frontMap, err := askedOracleFront()
	if err != nil {
		t.Fatalf("ASKED_ORACLE_FRONT: %v", err)
	}
	var front []types.FactID
	if frontMap != nil {
		for _, id := range frontMap[rec.ID] {
			front = append(front, types.FactID(id))
		}
		n := len(front)
		o.OracleFront = &n
	}
	var forcePrompt qa.QuestionType
	if v := os.Getenv("ASKED_FORCE_PROMPT"); v != "" {
		qts, err := qa.ParseQuestionTypes(v)
		if err != nil || len(qts) != 1 {
			t.Fatalf("ASKED_FORCE_PROMPT=%q: want one question type", v)
		}
		forcePrompt = qts[0]
		o.ForcePrompt = v
	}
	goldMap, err := askedGoldTypes()
	if err != nil {
		t.Fatalf("ASKED_GOLD_TYPES: %v", err)
	}
	var gold qa.QuestionType
	goldScope := envOr("ASKED_GOLD_SCOPE", "all")
	if goldScope != "all" && goldScope != "prompt" {
		t.Fatalf("ASKED_GOLD_SCOPE=%q: want all or prompt", goldScope)
	}
	if v, ok := goldMap[rec.ID]; ok {
		qts, err := qa.ParseQuestionTypes(v)
		if err != nil || len(qts) != 1 {
			t.Fatalf("ASKED_GOLD_TYPES[%s]=%q: want one question type", rec.ID, v)
		}
		if forcePrompt != "" {
			t.Fatalf("ASKED_GOLD_TYPES and ASKED_FORCE_PROMPT both force the type; set one")
		}
		gold = qts[0]
		o.GoldType, o.GoldScope = v, goldScope
	}
	onlyMap, err := askedOracleOnly()
	if err != nil {
		t.Fatalf("ASKED_ORACLE_ONLY: %v", err)
	}
	var only []types.FactID
	if onlyMap != nil {
		for _, id := range onlyMap[rec.ID] {
			only = append(only, types.FactID(id))
		}
		n := len(only)
		o.OracleOnly = &n
	}
	concise := os.Getenv("ASKED_CONCISE") == "1"
	o.Concise = concise
	recency, halfLife, recencyName := askedRecency(t)
	recencyGate := envOr("ASKED_RECENCY_GATE", "all")
	recencyOn := false
	if recency != "" {
		detected := qa.DetectRecentWork(rec.Question)
		switch recencyGate {
		case "all":
			recencyOn = true
		case "detector":
			recencyOn = detected
		case "label":
			recencyOn = slices.Contains(rec.Label.Templates, askedRecencyLabel)
		default:
			t.Fatalf("ASKED_RECENCY_GATE=%q: want all, detector or label", recencyGate)
		}
		o.Recency, o.RecencyGate, o.RecencyOn, o.RecentWork = recencyName, recencyGate, &recencyOn, &detected
	}
	ask := func(filter qa.FactFilter) (qa.Result, *qa.AskTrace, error) {
		tr := &qa.AskTrace{TopK: 1 << 30}
		var exp *qa.Experiment
		// Under the detector gate every record carries the setting and Ask
		// decides; under the others the harness does.
		if recency != "" && (recencyOn || recencyGate == "detector") {
			exp = &qa.Experiment{Recency: recency, RecencyHalfLife: halfLife, RecencyDetect: recencyGate == "detector"}
		}
		if scopeInIndex && filter != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.ScopeInIndex = append([]string{}, scope.Projects...)
		}
		if fusionWeights != "" {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.FusionWeights = fusionWeights
		}
		if userBoost > 0 {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.UserBoost = userBoost
		}
		if userBoostTypes != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.UserBoostTypes = userBoostTypes
		}
		if o.UserBoostNoTool {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.UserBoostNoToolStore = true
		}
		if o.UserBoostProv != "" {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.UserBoostProvenance = o.UserBoostProv
		}
		if o.Ablate != "" {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			if err := exp.Ablate(o.Ablate); err != nil {
				t.Fatal(err)
			}
		}
		if o.CandidateLimit > 0 {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.CandidateLimit = o.CandidateLimit
		}
		if o.WeightedPool {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.WeightedPool = true
		}
		if pl, err := qa.ParseParentLink(os.Getenv(qa.ParentLinkEnv)); err != nil {
			t.Fatalf("%s: %v", qa.ParentLinkEnv, err)
		} else if pl != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.ParentLink = pl
			o.ParentLink = os.Getenv(qa.ParentLinkEnv)
		}
		if location != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.Location = location
		}
		if rp, err := qa.ParseRecencyPrior(os.Getenv(qa.RecencyPriorEnv)); err != nil {
			t.Fatalf("%s: %v", qa.RecencyPriorEnv, err)
		} else if rp != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.RecencyPrior = rp
			o.RecencyPrior = os.Getenv(qa.RecencyPriorEnv)
		}
		if h, err := qa.ParseHybrid(os.Getenv(qa.HybridEnv)); err != nil {
			t.Fatalf("%s: %v", qa.HybridEnv, err)
		} else if h != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.Hybrid = h
			o.Hybrid = os.Getenv(qa.HybridEnv)
		}
		if tc, err := qa.ParseTrigramCand(os.Getenv(qa.TrigramCandEnv)); err != nil {
			t.Fatalf("%s: %v", qa.TrigramCandEnv, err)
		} else if tc != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.TrigramCand = tc
			o.TrigramCand = os.Getenv(qa.TrigramCandEnv)
		}
		if sl, err := qa.ParseSizeLimit(os.Getenv(qa.SizeLimitEnv)); err != nil {
			t.Fatalf("%s: %v", qa.SizeLimitEnv, err)
		} else if sl != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.SizeLimit = sl
			o.SizeLimit = os.Getenv(qa.SizeLimitEnv)
		}
		if nd, err := qa.ParseNearDup(os.Getenv(qa.NearDupEnv)); err != nil {
			t.Fatalf("%s: %v", qa.NearDupEnv, err)
		} else if nd != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.NearDup = nd
			o.NearDup = os.Getenv(qa.NearDupEnv)
		}
		if loc, err := qa.ParseLocality(os.Getenv(qa.LocalityEnv)); err != nil {
			t.Fatalf("%s: %v", qa.LocalityEnv, err)
		} else if loc != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.Locality = loc
			o.Locality = os.Getenv(qa.LocalityEnv)
			if tail, err := qa.ParseLocTail(os.Getenv(qa.LocTailEnv)); err != nil {
				t.Fatalf("%s: %v", qa.LocTailEnv, err)
			} else if tail != "" {
				lc := *loc
				lc.Tail = tail
				exp.Locality = &lc
				o.LocTail = tail
			}
		}
		if qe := queryExpansionFromEnv(t); qe != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.QueryExpansion = qe
			o.QueryExpansion = os.Getenv(qa.QueryExpansionEnv)
		}
		if rr, err := qa.ParseRerank(os.Getenv(qa.RerankEnv)); err != nil {
			t.Fatalf("%s: %v", qa.RerankEnv, err)
		} else if rr != nil {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			if path := os.Getenv("ASKED_RERANK_DUMP"); path != "" {
				id := rec.ID
				rr.Dump = func(rows []qa.RerankRow) { dumpRerank(t, path, id, rows) }
			}
			if path := os.Getenv("ASKED_RERANK_EXTERNAL"); path != "" {
				rr.External = rerankExternal(t, path)[rec.ID]
			}
			exp.Rerank = rr
			o.Rerank = os.Getenv(qa.RerankEnv)
		}
		if o.ToolFactor > 0 || o.FactTokenCap > 0 || o.ContextBudget > 0 {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.ToolFactor, exp.FactTokenCap, exp.ContextBudget = o.ToolFactor, o.FactTokenCap, o.ContextBudget
		}
		if len(front) > 0 || forcePrompt != "" {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.FrontIDs = front
			if forcePrompt != "" {
				exp.ForceType, exp.ForcePromptOnly = forcePrompt, true
			}
		}
		if gold != "" || len(only) > 0 || concise {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			if gold != "" {
				exp.ForceType, exp.ForcePromptOnly = gold, goldScope == "prompt"
			}
			exp.OnlyIDs, exp.ConcisePrompt = only, concise
		}
		if extractBulletsFromEnv(t) {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			applyExtractBullets(t, exp)
		}
		if readerVerifyFromEnv(t) {
			if exp == nil {
				exp = &qa.Experiment{}
			}
			exp.ReaderVerify = true
		}
		// The CLI passes its --max-facts default (150), not explicit, so the
		// question's shape sets the budget.
		res, err := p.Ask(rec.Question, 150, filter, qa.AskOptions{
			Now: rec.cutoff, Asker: asker, SkipTrimWarning: true, Trace: tr, Experiment: exp,
		})
		return res, tr, err
	}
	res, tr, err := ask(filter)
	if n := rewriteMisses.Load(); n > 0 {
		t.Fatalf("rewrite cache: %d questions had no entry", n)
	}
	if err == nil && res.FactsConsulted == 0 && filter != nil {
		o.Broadened = true
		allowed, filter = nil, nil
		res, tr, err = ask(nil)
	}
	if err != nil {
		o.Error = err.Error()
	}
	if reader != nil {
		reader.fillAskedReply(t, mdb, rec, twins, recReader, promptLabel, res, o)
	}
	o.RegexType = string(res.QuestionType)
	o.Budget, o.BudgetSource = tr.ResolvedBudget, tr.BudgetSource
	o.QueryRewrites = tr.QueryRewrites
	o.RerankMs, o.RerankStatsMs = tr.RerankMs, tr.RerankStatsMs
	if o.ParentLink != "" {
		o.ParentLinkAdmitted = []string{}
		for _, id := range tr.ParentLinkAdmitted {
			o.ParentLinkAdmitted = append(o.ParentLinkAdmitted, string(id))
		}
	}
	if o.NearDup != "" {
		o.NearDupCollapsed = append([]qa.NearDupCollapsed{}, tr.NearDupCollapsed...)
	}
	if o.Locality != "" {
		o.LocalityTrace = tr.Locality
	}
	if o.RecencyPrior != "" && tr.Target != nil {
		on := tr.Target.RecentWork
		o.RecencyPriorOn = &on
	}
	o.FallbackReason = tr.FallbackReason
	o.TimeWindow = tr.TimeFilter.PatternIndex >= 0
	o.ContextDropped = len(tr.ContextDropped)
	if frontMap != nil || os.Getenv("ASKED_CONTEXT_LIST") == "1" {
		listed := make([]types.FactID, 0, len(tr.ContextFacts)+len(tr.ContextDropped))
		for _, f := range tr.ContextFacts {
			listed = append(listed, f.ID)
		}
		listed = append(listed, tr.ContextDropped...)
		if frontMap != nil {
			in := map[types.FactID]bool{}
			for _, id := range listed {
				in[id] = true
			}
			n := 0
			for _, id := range front {
				if in[id] {
					n++
				}
			}
			o.OracleFrontListed = &n
		}
		if os.Getenv("ASKED_CONTEXT_LIST") == "1" {
			fs, err := mdb.Store.GetMany(listed)
			if err != nil {
				t.Fatalf("%s: context list: %v", rec.ID, err)
			}
			size := map[types.FactID]int{}
			for _, f := range fs {
				size[f.ID] = types.EstimateTokens(f.Content)
			}
			o.ContextList = []askedListedFact{}
			for _, id := range listed {
				n, ok := size[id]
				if !ok {
					t.Fatalf("%s: context list: a listed fact is not in the store", rec.ID)
				}
				o.ContextList = append(o.ContextList, askedListedFact{ID: string(id), Tokens: n})
			}
		}
	}
	o.RetrievalMs = res.RetrievalMs
	o.ReaderIDs = append(o.ReaderIDs, res.FactIDs...)
	excerpts := map[string]string{}
	for _, id := range tr.ContextExcerpted {
		excerpts[string(id)] = ""
	}
	for _, f := range tr.ContextFacts {
		o.ReaderTokens += types.EstimateTokens(f.Content)
		if _, ok := excerpts[string(f.ID)]; ok {
			excerpts[string(f.ID)] = f.Content
		}
	}
	for _, id := range tr.ContextExcerpted {
		o.ReaderExcerpted = append(o.ReaderExcerpted, string(id))
	}
	if path := os.Getenv("ASKED_EXCERPT_DUMP"); path != "" && len(tr.ContextExcerpted) > 0 {
		dumpExcerpts(t, path, rec.ID, tr.ContextExcerpted, excerpts)
	}

	// The served recall: the windowed one unless Ask fell back. Under
	// ASKED_RECENCY=expand the reader list joins several recalls; the
	// candidates are then the widest one's (the unfiltered recall when it
	// ran, else the last window's), so candidate ranks and the "cut by
	// budget" fate describe that recall only.
	var served *qa.AskRecall
	for i := range tr.Recalls {
		r := &tr.Recalls[i]
		if (tr.FallbackReason == "" && r.Label == "windowed") || (tr.FallbackReason != "" && r.Label == "unfiltered") {
			served = r
		}
	}
	if served == nil && tr.FallbackReason == "expanded" && len(tr.Recalls) > 0 {
		served = &tr.Recalls[len(tr.Recalls)-1]
	}
	echo := promptEchoIDs(t, filepath.Join(dir, "facts", "shmem.db"), rec.Question)
	var cands []askedCandidate
	// Per-index rankings of the served recall, with the candidates'
	// exclusions applied (see the file comment).
	var kwRank, embRank, recRank map[string]int
	expanded := map[string]bool{}
	keep := func(id types.FactID) bool { return (allowed == nil || allowed[id]) && !echo[id] }
	indexRank := func(ids []types.FactID) map[string]int {
		m := map[string]int{}
		for _, id := range ids {
			if keep(id) {
				if _, ok := m[string(id)]; !ok {
					m[string(id)] = len(m) + 1
				}
			}
		}
		return m
	}
	if served != nil && served.Trace != nil {
		rt := served.Trace
		o.Recall, o.FullScan = served.Label, rt.FullScan
		o.StoreHasTool = rt.StoreHasTool
		o.KeywordMs = rt.KeywordMs
		if rt.Keyword != nil {
			o.KeywordDepth = rt.Keyword.Depth
		}
		floorBefore := map[types.FactID]bool{}
		if rt.Downweight != nil {
			for _, c := range rt.Downweight.Changed {
				if rt.Floor > 0 && c.Before == rt.Floor {
					floorBefore[c.ID] = true
				}
			}
		}
		if kt := rt.Keyword; kt != nil {
			if len(kt.Hits) < kt.Total {
				t.Fatalf("%s: keyword ranking truncated (%d of %d)", rec.ID, len(kt.Hits), kt.Total)
			}
			ids := make([]types.FactID, len(kt.Hits))
			for i, h := range kt.Hits {
				ids[i] = h.ID
			}
			kwRank = indexRank(ids)
		}
		scored := func(it *db.IndexTrace) map[string]int {
			if it == nil {
				return nil
			}
			if len(it.Items) < it.Total {
				t.Fatalf("%s: index ranking truncated (%d of %d)", rec.ID, len(it.Items), it.Total)
			}
			ids := make([]types.FactID, len(it.Items))
			for i, x := range it.Items {
				ids[i] = x.ID
			}
			return indexRank(ids)
		}
		embRank, recRank = scored(rt.Embedding), scored(rt.Recency)
		if rt.Expansion != nil {
			for _, n := range rt.Expansion.Neighbours {
				if !n.AlreadyRanked && !n.Missing {
					expanded[string(n.ID)] = true
				}
			}
		}
		for _, it := range rt.Final.Items {
			if !keep(it.ID) {
				continue
			}
			padded := rt.Floor > 0 && (it.Score == rt.Floor || floorBefore[it.ID])
			var via string
			for _, x := range []struct {
				c string
				m map[string]int
			}{{"k", kwRank}, {"e", embRank}, {"r", recRank}} {
				if _, ok := x.m[string(it.ID)]; ok {
					via += x.c
				}
			}
			cands = append(cands, askedCandidate{ID: string(it.ID), Score: it.Score, Padded: padded,
				Indexes: via, Expanded: expanded[string(it.ID)]})
		}
		if len(rt.Final.Items) < rt.Final.Total {
			t.Fatalf("%s: final ranking truncated (%d of %d)", rec.ID, len(rt.Final.Items), rt.Final.Total)
		}
		if path := os.Getenv("ASKED_CANDIDATE_DUMP"); path != "" {
			dumpCandidates(t, path, rec.ID, rt, cands, o.ReaderIDs)
		}
	}
	o.CandidateTotal = len(cands)
	if facts, postings, trigrams, buildMs := mdb.TrigramIndexStats(); facts > 0 {
		o.TrigramIndex = &askedTrigramIndex{Facts: facts, Postings: postings, Trigrams: trigrams, BuildMs: buildMs}
	}
	candRank := map[string]int{}
	for i, c := range cands {
		candRank[c.ID] = i + 1
		if c.Padded {
			o.CandidatesPadded++
		}
	}
	if len(cands) > nCand {
		o.Candidates = cands[:nCand]
	} else if cands != nil {
		o.Candidates = cands
	}

	o.ReaderDisplayIDs = displayOrder(t, mdb, res.FactIDs, asker)
	readerRank, displayRank := rankMap(o.ReaderIDs), rankMap(o.ReaderDisplayIDs)
	padded := map[string]bool{}
	for _, c := range cands {
		if c.Padded {
			padded[c.ID] = true
		}
	}
	visible := map[types.FactID]bool{}
	var ids []types.FactID
	for _, id := range rec.Label.Evidence {
		ids = append(ids, types.FactID(id))
		for _, tw := range twins[id] {
			ids = append(ids, types.FactID(tw))
		}
	}
	if fs, err := mdb.Store.GetMany(ids); err == nil {
		for _, f := range fs {
			visible[f.ID] = true
		}
	}
	outcome := func(id string) askedOutcome {
		v := visible[types.FactID(id)]
		return askedOutcome{
			Visible: v, InScope: v && (allowed == nil || allowed[types.FactID(id)]),
			RankReader: rankPtr(readerRank, id), RankReaderDisplay: rankPtr(displayRank, id),
			RankCandidates: rankPtr(candRank, id), Padded: padded[id],
			RankKeyword: rankPtr(kwRank, id), RankEmbedding: rankPtr(embRank, id), RankRecency: rankPtr(recRank, id),
			Expanded: expanded[id],
		}
	}
	for _, id := range rec.Label.Evidence {
		own := outcome(id)
		e := askedEvidence{ID: id, askedOutcome: own, Twins: twins[id]}
		if len(e.Twins) > 0 {
			all := []askedOutcome{own}
			for _, tw := range e.Twins {
				all = append(all, outcome(tw))
			}
			if best := bestOutcome(all); !sameOutcome(best, own) {
				e.askedOutcome, e.TwinUsed, e.Own = best, true, &own
			}
		}
		if e.RankReader != nil {
			sent := id
			for _, tw := range e.Twins {
				if r := readerRank[tw]; r == *e.RankReader {
					sent = tw
				}
			}
			if cut, ok := excerpts[sent]; ok {
				e.Excerpt = excerptCheck(t, mdb, rec.Question, sent, cut)
			}
		}
		o.Evidence = append(o.Evidence, e)
	}
}

// dumpExcerpts appends one JSON line per excerpted fact ({"record", "id",
// "excerpt"}) to path, for offline checks of what a cut kept. It writes
// fact text: point it at a scratch file, not at a run's outputs.
func dumpExcerpts(t *testing.T, path, record string, ids []types.FactID, excerpts map[string]string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("excerpt dump: %v", err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, id := range ids {
		if err := enc.Encode(map[string]string{"record": record, "id": string(id), "excerpt": excerpts[string(id)]}); err != nil {
			t.Fatalf("excerpt dump: %v", err)
		}
	}
}

// askedTrigramIndex is the trigram index's size and build time.
type askedTrigramIndex struct {
	Facts    int     `json:"facts"`
	Postings int     `json:"postings"`
	Trigrams int     `json:"trigrams"`
	BuildMs  float64 `json:"build_ms"`
}

// dumpCandidates appends one JSON line for a record: every candidate of the
// served recall in final rank order, with its final score, the score each
// index gave it (absent when the index did not hold it), the fused score
// before the read-time weights and the weight applied, and whether it was
// sent; plus the sent ids in reader order. Ids and numbers only.
func dumpCandidates(t *testing.T, path, record string, rt *db.RecallTrace, cands []askedCandidate, sent []string) {
	t.Helper()
	kw, emb, rcy, tri := map[types.FactID]float64{}, map[types.FactID]float64{}, map[types.FactID]float64{}, map[types.FactID]float64{}
	if rt.Keyword != nil {
		for _, h := range rt.Keyword.Hits {
			kw[h.ID] = h.Score
		}
	}
	for _, x := range []struct {
		it *db.IndexTrace
		m  map[types.FactID]float64
	}{{rt.Embedding, emb}, {rt.Recency, rcy}, {rt.Trigram, tri}} {
		if x.it != nil {
			for _, s := range x.it.Items {
				x.m[s.ID] = s.Score
			}
		}
	}
	type changed struct{ before, weight float64 }
	dw := map[types.FactID]changed{}
	if rt.Downweight != nil {
		if len(rt.Downweight.Changed) < rt.Downweight.ChangedTotal {
			t.Fatalf("%s: candidate dump: weight list truncated", record)
		}
		for _, c := range rt.Downweight.Changed {
			dw[c.ID] = changed{c.Before, c.Weight}
		}
	}
	isSent := map[string]bool{}
	for _, id := range sent {
		isSent[id] = true
	}
	opt := func(m map[types.FactID]float64, id types.FactID) *float64 {
		if v, ok := m[id]; ok {
			return &v
		}
		return nil
	}
	type row struct {
		ID       string   `json:"id"`
		Rank     int      `json:"rank"`
		Score    float64  `json:"score"`
		Keyword  *float64 `json:"kw,omitempty"`
		Emb      *float64 `json:"emb,omitempty"`
		Recency  *float64 `json:"rec,omitempty"`
		Trigram  *float64 `json:"tri,omitempty"`
		Before   *float64 `json:"before,omitempty"`
		Weight   *float64 `json:"w,omitempty"`
		Padded   bool     `json:"padded,omitempty"`
		Expanded bool     `json:"expanded,omitempty"`
		Sent     bool     `json:"sent,omitempty"`
	}
	rows := make([]row, 0, len(cands))
	for i, c := range cands {
		id := types.FactID(c.ID)
		r := row{ID: c.ID, Rank: i + 1, Score: c.Score, Keyword: opt(kw, id), Emb: opt(emb, id),
			Recency: opt(rcy, id), Trigram: opt(tri, id), Padded: c.Padded, Expanded: c.Expanded, Sent: isSent[c.ID]}
		if d, ok := dw[id]; ok {
			b, w := d.before, d.weight
			r.Before, r.Weight = &b, &w
		}
		rows = append(rows, r)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("candidate dump: %v", err)
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(map[string]any{"record": record, "combination": rt.Combination,
		"candidates": rows, "sent": sent, "keyword_ms": rt.KeywordMs, "trigram_ms": rt.TrigramMs}); err != nil {
		t.Fatalf("candidate dump: %v", err)
	}
}

// excerptCheck counts the question's keyword tokens fact id contains whole
// and in its excerpt cut (askedExcerpt).
func excerptCheck(t *testing.T, mdb *db.MemoryDB, question, id, cut string) *askedExcerpt {
	t.Helper()
	fs, err := mdb.Store.GetMany([]types.FactID{types.FactID(id)})
	if err != nil || len(fs) == 0 {
		t.Fatalf("excerpt check: read %s: %v", id, err)
	}
	whole := map[string]bool{}
	for _, w := range llm.FilterQueryTokens(fs[0].Content) {
		whole[w] = true
	}
	part := map[string]bool{}
	for _, w := range llm.FilterQueryTokens(cut) {
		part[w] = true
	}
	x := &askedExcerpt{ID: id}
	for _, w := range llm.FilterQueryTokens(question) {
		if whole[w] {
			x.Shared++
			if part[w] {
				x.Kept++
			}
		}
	}
	return x
}

// embedAsOf rolls the work copy back to cutoff (the first record's, the
// latest) and embeds every fact left, by building the embedding index once.
// Later cutoffs only delete facts, and a fact's vectors go with it, so the
// vectors stay exactly those of the facts present.
func embedAsOf(t *testing.T, dir, file string, cutoff time.Time, model string) {
	t.Helper()
	if err := asOf(file, cutoff); err != nil {
		t.Fatalf("embed: as-of cutoff: %v", err)
	}
	t0 := time.Now()
	mdb, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("embed: open store: %v", err)
	}
	n, _ := mdb.Len()
	// The first recall builds the index, embedding every fact without a
	// vector.
	if _, err := mdb.Recall("embedding index build", 1, 0); err != nil {
		t.Fatalf("embed: %v", err)
	}
	mdb.Close()
	t.Logf("embedded %d facts with %s in %s", n, model, time.Since(t0).Round(time.Millisecond))
}

func rankMap(ids []string) map[string]int {
	m := make(map[string]int, len(ids))
	for i, id := range ids {
		if _, ok := m[id]; !ok {
			m[id] = i + 1
		}
	}
	return m
}

func rankPtr(m map[string]int, id string) *int {
	if r, ok := m[id]; ok {
		return &r
	}
	return nil
}

// promptEchoIDs lists the facts Ask's prompt-echo check would drop: content
// equal to the question after normalisation (qa.normalizeForPromptMatch).
func promptEchoIDs(t *testing.T, path, question string) map[types.FactID]bool {
	t.Helper()
	norm := askedNormalize(question)
	out := map[types.FactID]bool{}
	if norm == "" {
		return out
	}
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT id, content FROM facts WHERE length(content) <= ?`, 2*len(question)+64)
	if err != nil {
		t.Fatalf("prompt echo: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, c string
		if err := rows.Scan(&id, &c); err != nil {
			t.Fatal(err)
		}
		if askedNormalize(c) == norm {
			out[types.FactID(id)] = true
		}
	}
	return out
}

// askedNormalize is qa.normalizeForPromptMatch, which is unexported.
func askedNormalize(s string) string {
	s = strings.ToLower(s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, "?.!,;: \t\n\r")
	return strings.TrimSpace(s)
}

// displayOrder is the order the reader sees ids in: qa.FormatContextNamed's
// date and session grouping, read back by formatting the facts with their
// ids as content.
func displayOrder(t *testing.T, mdb *db.MemoryDB, ids []string, asker []string) []string {
	t.Helper()
	if len(ids) == 0 {
		return []string{}
	}
	fids := make([]types.FactID, len(ids))
	for i, id := range ids {
		fids[i] = types.FactID(id)
	}
	got, err := mdb.Store.GetMany(fids)
	if err != nil {
		t.Fatalf("display order: %v", err)
	}
	byID := map[types.FactID]types.Fact{}
	for _, f := range got {
		byID[f.ID] = f
	}
	facts := make([]types.Fact, 0, len(ids))
	for _, id := range fids {
		f, ok := byID[id]
		if !ok {
			continue
		}
		f.Content = "\x01" + string(f.ID) + "\x02"
		facts = append(facts, f)
	}
	text := qa.FormatContextNamed(facts, 0, asker, nil)
	out := []string{}
	for {
		i := strings.IndexByte(text, '\x01')
		if i < 0 {
			break
		}
		j := strings.IndexByte(text[i:], '\x02')
		if j < 0 {
			break
		}
		out = append(out, text[i+1:i+j])
		text = text[i+j+1:]
	}
	if len(out) != len(facts) {
		t.Fatalf("display order: read back %d of %d facts", len(out), len(facts))
	}
	return out
}

var rerankDumpMu sync.Mutex

// dumpRerank appends one question's rerank features to path.
func dumpRerank(t *testing.T, path, record string, rows []qa.RerankRow) {
	rerankDumpMu.Lock()
	defer rerankDumpMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Errorf("rerank dump: %v", err)
		return
	}
	defer f.Close()
	line, _ := json.Marshal(map[string]any{"record": record, "rows": rows})
	f.Write(append(line, '\n'))
}

var (
	rerankExtOnce sync.Once
	rerankExt     map[string]map[types.FactID]float64
)

// rerankExternal reads ASKED_RERANK_EXTERNAL once.
func rerankExternal(t *testing.T, path string) map[string]map[types.FactID]float64 {
	rerankExtOnce.Do(func() {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ASKED_RERANK_EXTERNAL: %v", err)
		}
		if err := json.Unmarshal(data, &rerankExt); err != nil {
			t.Fatalf("ASKED_RERANK_EXTERNAL: %v", err)
		}
	})
	return rerankExt
}
