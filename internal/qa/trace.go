package qa

import (
	"os"
	"strconv"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// AskTrace records what one Pipeline.Ask did on the way to its prompt: how
// the question was classified and budgeted, the time window it inferred,
// each recall it ran (with the db-level trace), the facts it dropped and
// why, and the facts that reached the prompt. It is opt-in diagnostics: set
// AskOptions.Trace to a non-nil value and Ask fills it. It does not change
// the answer.
//
// Ask overwrites every field except TopK on entry.
type AskTrace struct {
	// TopK is passed to each RecallTrace (0 = db.DefaultTraceTopK). Set by
	// the caller; Ask leaves it as given.
	TopK int `json:"top_k,omitempty"`

	Question     string        `json:"question"`
	Now          time.Time     `json:"now"`
	QuestionType QuestionType  `json:"question_type"`
	Classify     ClassifyTrace `json:"classify"`
	// Classifier and EmbedClassify are set only under the embedding router
	// (Experiment.Classifier "embed"): Classifier is "embed", or
	// "embed-fallback-regex" when the model could not be loaded, and
	// EmbedClassify the router's decision (nil on the fallback).
	Classifier    string              `json:"classifier,omitempty"`
	EmbedClassify *EmbedClassifyTrace `json:"embed_classify,omitempty"`
	// Target is the router's decision (QuestionTarget); QuestionType is
	// its RetrievalType.
	Target *QuestionTarget `json:"target,omitempty"`

	// Budget routing: the caller's maxFacts and whether they chose it, the
	// raw SHMEM_QA_MAX_FACTS value if set, the budget used, and which of
	// "env", "caller", or "type" supplied it.
	CallerMaxFacts int    `json:"caller_max_facts"`
	Explicit       bool   `json:"explicit"`
	EnvOverride    string `json:"env_override,omitempty"`
	ResolvedBudget int    `json:"resolved_budget"`
	BudgetSource   string `json:"budget_source"`

	TimeFilter        TimeFilterTrace `json:"time_filter"`
	DownweightEnabled bool            `json:"downweight_enabled"`
	MetaFilter        bool            `json:"meta_filter,omitempty"`

	// Recalls lists each db.Recall in the order run: a "windowed" one when
	// the question had a time window, then an "unfiltered" one when that
	// was skipped, failed, or came back empty (FallbackReason: "no window",
	// "windowed error", or "windowed returned 0"; "" when the windowed
	// recall was used).
	Recalls        []AskRecall `json:"recalls"`
	FallbackReason string      `json:"fallback_reason,omitempty"`

	// Drops lists facts the keep check rejected, in the order seen.
	Drops []FactDrop `json:"drops,omitempty"`

	// Self is set for a self-question with a known asker.
	Self *SelfTrace `json:"self,omitempty"`

	// ContextBudget is the token budget fitContextBudget packed into;
	// ContextDropped and ContextExcerpted are the facts it left out and the
	// facts it cut to excerpts.
	ContextBudget    int            `json:"context_budget,omitempty"`
	ContextDropped   []types.FactID `json:"context_dropped,omitempty"`
	ContextExcerpted []types.FactID `json:"context_excerpted,omitempty"`
	// ContextFacts are the facts kept, as the reader gets them (an
	// excerpted fact's content is its excerpt). Not in the JSON form.
	ContextFacts []types.Fact `json:"-"`

	// FactIDs are the facts in the prompt, in prompt order (Result.FactIDs).
	FactIDs []string `json:"fact_ids"`

	// Experiment is a copy of AskOptions.Experiment when one was given.
	Experiment *Experiment `json:"experiment,omitempty"`
	// WindowBackfill is set when Experiment.WindowMinFacts backfilled a
	// short windowed recall from the unfiltered ranking (the "backfill"
	// recall in Recalls).
	WindowBackfill *WindowBackfillTrace `json:"window_backfill,omitempty"`
	// NeighboursAdded counts the neighbours Experiment.Neighbours placed
	// behind the top facts, before the cut back to the list's length; nil
	// when the experiment is off.
	NeighboursAdded *int `json:"neighbours_added,omitempty"`
	// ParentLinkAdmitted lists the facts Experiment.ParentLink promoted
	// into the budget; nil when the experiment is off.
	ParentLinkAdmitted []types.FactID `json:"parent_link_admitted,omitempty"`
	// Locality records what Experiment.Locality lifted into the budget;
	// nil when the experiment is off.
	Locality *LocalityTrace `json:"locality,omitempty"`
	// NearDupCollapsed lists the facts Experiment.NearDup folded into a
	// similar, kept fact; nil when the experiment is off.
	NearDupCollapsed []NearDupCollapsed `json:"near_dup_collapsed,omitempty"`
	// ReaderDedupCollapsed lists the records Experiment.ReaderDedup took
	// out of the reader's context, each with the record shown for it.
	ReaderDedupCollapsed []NearDupCollapsed `json:"reader_dedup_collapsed,omitempty"`

	// QueryRewrites is the number of rewrites Experiment.QueryExpansion
	// searched alongside the question.
	QueryRewrites int `json:"query_rewrites,omitempty"`

	// RerankMs is the time Experiment.Rerank took for this question.
	RerankMs float64 `json:"rerank_ms,omitempty"`
	// RerankStatsMs is the part of RerankMs spent building the store's
	// statistics (0 when they were cached).
	RerankStatsMs float64 `json:"rerank_stats_ms,omitempty"`
}

// WindowBackfillTrace records a WindowMinFacts backfill: how many facts the
// windowed recall kept (fewer than the minimum), and how many the merged
// list held after the keep check and the cut to the budget.
type WindowBackfillTrace struct {
	WindowedKept int `json:"windowed_kept"`
	Returned     int `json:"returned"`
}

// AskRecall is one db.Recall run by Ask.
type AskRecall struct {
	Label string          `json:"label"`
	Error string          `json:"error,omitempty"`
	Facts int             `json:"facts"`
	Trace *db.RecallTrace `json:"trace"`
}

// FactDrop is one fact the keep check rejected. Stage is "recall" (from
// the recall result) or "self sample" (from the asker's own facts). Reason
// is "caller filter", "meta", or "prompt echo".
type FactDrop struct {
	ID     types.FactID `json:"id"`
	Stage  string       `json:"stage"`
	Reason string       `json:"reason"`
}

// SelfTrace records the asker sample for a self-question: the sampled fact
// IDs in order, whether the question's window found none and the sample was
// retried without it, and the sampling error, if any.
type SelfTrace struct {
	SampleIDs      []types.FactID `json:"sample_ids"`
	WindowFellBack bool           `json:"window_fell_back,omitempty"`
	Error          string         `json:"error,omitempty"`
}

// budgetSource mirrors routeMaxFacts's precedence without its warning,
// returning which input supplied the budget and the raw override value.
func budgetSource(callerMaxFacts int, explicit bool) (source, env string) {
	env = os.Getenv(envMaxFactsOverride)
	if env != "" {
		if mf, err := strconv.Atoi(env); err == nil && mf > 0 {
			return "env", env
		}
	}
	if explicit && callerMaxFacts > 0 {
		return "caller", env
	}
	return "type", env
}

func idsOf(facts []types.Fact) []types.FactID {
	ids := make([]types.FactID, len(facts))
	for i, f := range facts {
		ids[i] = f.ID
	}
	return ids
}
