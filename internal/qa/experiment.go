package qa

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Experiment selects opt-in retrieval variants for measurement (the no-model
// retrieval replay). A nil *Experiment, or a zero value, is production
// behaviour exactly: Ask returns the same facts in the same order. Nothing
// here reads the environment; the caller fills the struct.
type Experiment struct {
	// TimeFilter picks the relative-time pattern table:
	//
	//	"" or "default"  relTimePatterns, as in production.
	//	"narrow"         relTimePatternsNarrow: the same table since v0.3.34.
	//	"legacy"         relTimePatternsLegacy: the default before v0.3.34.
	//	"off"            no time window for any question.
	TimeFilter string `json:"time_filter,omitempty"`

	// Classifier picks the question classifier:
	//
	//	""       ClassifyQuestion's regex lists, as in production.
	//	"embed"  the embedding router (embed_classify.go): the type of the
	//	         nearest hand-written exemplar under a static POTION
	//	         embedding, or default when it abstains. It replaces every
	//	         regex decision, self included, and its type also sets
	//	         Recall's temporal hint (on exactly when the type is
	//	         temporal) in place of the db package's own regex list.
	//	         When the model cannot be loaded, Ask warns once and uses
	//	         the regex classifier.
	Classifier string `json:"classifier,omitempty"`

	// WindowMinFacts, when > 0 and the question has a time window, backfills
	// a windowed recall that kept fewer than this many facts: the in-window
	// facts come first, then the unfiltered ranking, deduplicated, up to
	// the budget. 0 is production: the unfiltered recall runs only when the
	// windowed one returned nothing.
	WindowMinFacts int `json:"window_min_facts,omitempty"`

	// Neighbours adds the turns around the top-ranked facts after the
	// budget cut (expandNeighbours):
	//
	//	""         off (production).
	//	"time"     the facts adjacent in the store's global time order
	//	           (store.Neighbors), whatever their session.
	//	"session"  the turns of the same session (metadata session_id) whose
	//	           turn_idx is within NeighbourSpan of the anchor's.
	Neighbours string `json:"neighbours,omitempty"`
	// NeighbourTop is how many of the top facts are anchors (0 = 10).
	NeighbourTop int `json:"neighbour_top,omitempty"`
	// NeighbourSpan is how many facts before and after each anchor are
	// added (0 = 1).
	NeighbourSpan int `json:"neighbour_span,omitempty"`

	// SessionTurns, when set, replaces the "session" mode's metadata scan
	// of the store: it returns the ids of the facts with this session_id
	// and turn_idx, in store order. The scan has no index to use and costs
	// about 100 ms per anchor on a 200k-fact store; a caller that inserted
	// the facts itself (the replay) can build this map once instead. It
	// must agree with the store's metadata; nothing checks that.
	SessionTurns func(sessionID string, turnIdx int) []types.FactID `json:"-"`

	// ParentLink, when set, promotes facts linked by capture metadata to
	// the top facts from just below the budget cut into it, in place of the
	// lowest-ranked ones (see ParentLink). nil is production.
	ParentLink *ParentLink `json:"parent_link,omitempty"`

	// RecencyPrior lifts newer facts, fully for questions about recent
	// work or the latest state and weakly (or not) for the rest
	// (RecencyPrior). nil is production.
	RecencyPrior *RecencyPrior `json:"recency_prior,omitempty"`

	// Hybrid tunes the fusion of embedding and keyword candidates when an
	// embedding index is configured (Hybrid). nil is production.
	Hybrid *Hybrid `json:"hybrid,omitempty"`
	// TrigramCand adds a rarity-weighted character trigram candidate
	// source to every recall (TrigramCand). nil is production.
	TrigramCand *TrigramCand `json:"trigram_cand,omitempty"`

	// SizeLimit cuts every fact sent to a set size before the context
	// budget fills, and may scale the fact-count budget (SizeLimit). nil
	// is production.
	SizeLimit *SizeLimit `json:"size_limit,omitempty"`

	// NearDup collapses near-duplicate facts in the ranking before the
	// budget is filled (NearDup). nil is production.
	NearDup *NearDup `json:"near_dup,omitempty"`

	// Locality lets score flow from the top facts to the facts linked to
	// them (same session, shared rare identifier) before the budget cut
	// (Locality). nil is production.
	Locality *Locality `json:"locality,omitempty"`

	// QueryExpansion searches a few model-written rewrites of the question
	// alongside it and fuses the rankings (QueryExpansion). nil is
	// production.
	QueryExpansion *QueryExpansion `json:"query_expansion,omitempty"`

	// Rerank rescores the top of the fused ranking before the budget cut
	// with local features (Rerank). nil is production.
	Rerank *Rerank `json:"rerank,omitempty"`

	// The fields below pass through to every Recall Ask makes, as a
	// db.RecallExperiment (see there for the exact semantics).
	//
	// CandidateLimit (> 0) replaces the per-index candidate limit on the
	// capped path. NoRecency turns off the recency candidates. CappedPath
	// takes the capped path whatever the store's size (full-scan threshold
	// 0). DropTimeWords removes the words of time phrases (the temporal
	// hint patterns and this package's relative-time table) from the
	// keyword query; DropCommonFraction (> 0) removes tokens matching more
	// than that fraction of the store's facts. NoUserBoost scores
	// user-written keyword hits like any other, and UserBoost (> 0)
	// replaces their boost of 2 with its own factor; Fusion "rrf" fuses the
	// index rankings by reciprocal rank even without an embedding index.
	CandidateLimit int `json:"candidate_limit,omitempty"`
	// WeightedPool cuts each index's candidate pool by its score times
	// the question type's down-weights, not by its score alone
	// (db.RecallExperiment.WeightedPool). The weights are unchanged.
	WeightedPool       bool    `json:"weighted_pool,omitempty"`
	NoRecency          bool    `json:"no_recency,omitempty"`
	CappedPath         bool    `json:"capped_path,omitempty"`
	DropTimeWords      bool    `json:"drop_time_words,omitempty"`
	DropCommonFraction float64 `json:"drop_common_fraction,omitempty"`
	NoUserBoost        bool    `json:"no_user_boost,omitempty"`
	UserBoost          float64 `json:"user_boost,omitempty"`
	Fusion             string  `json:"fusion,omitempty"`

	// UserBoostTypes, when non-nil, keeps the keyword index's user boost
	// only for questions whose routed retrieval type
	// (QuestionTarget.RetrievalType) is listed; every other question is
	// scored as under NoUserBoost. A listed type keeps UserBoost when set,
	// the production 2 otherwise. nil is production. The type comes from
	// the experiment's router, so it follows Classifier and RegexSet.
	UserBoostTypes []QuestionType `json:"user_boost_types,omitempty"`

	// UserBoostNoToolStore keeps the user boost only while the store holds
	// no tool-output facts, and scores every recall as under NoUserBoost
	// otherwise (db.RecallExperiment.UserBoostNoToolStore). false is
	// production.
	UserBoostNoToolStore bool `json:"user_boost_no_tool_store,omitempty"`

	// UserBoostProvenance narrows the user boost to user turns of one
	// origin: "person" (typed by a person, not a message from another
	// agent, a notification or other harness-injected text) or
	// "agent-message" (the reverse, for contrast). Either also stops the
	// "[user]" content tag from counting
	// (db.RecallExperiment.UserBoostProvenance). "" is production.
	UserBoostProvenance string `json:"user_boost_provenance,omitempty"`

	// RegexSet picks the pattern lists that read the question, both the
	// question-type classifier here (which sets the fact budget, the
	// down-weighting, and the reader prompt) and the temporal hint in
	// db.Recall (recency candidates and temporal expansion):
	//
	//	""         the production lists.
	//	"reduced"  the production lists without the patterns judged too
	//	           rigid or too loose (reducedClassifier here,
	//	           db.RecallExperiment.RegexSet for the hint).
	RegexSet string `json:"regex_set,omitempty"`

	// KeepPrompts, with a non-production RegexSet, limits that set to
	// retrieval (the fact budget, the down-weighting, the self sample, and
	// the temporal hint). The reader prompt and the answer extraction use
	// the production classifier's type, as without an experiment.
	KeepPrompts bool `json:"keep_prompts,omitempty"`

	// ForceType, when set, replaces the classifier's decision with this
	// type: a measurement seam for "what if the question were classified
	// correctly", where a benchmark passes its own gold type. Under
	// ForcePromptOnly only the reader prompt and the answer extraction
	// follow it, and retrieval (budget, down-weighting, self sample) keeps
	// the classifier's type; otherwise every stage follows it. Recall's
	// temporal hint is its own pattern list in both cases, as in production.
	ForceType       QuestionType `json:"force_type,omitempty"`
	ForcePromptOnly bool         `json:"force_prompt_only,omitempty"`

	// Extract changes the answer extraction after the reader replies:
	//
	//	""              ExtractAnswer, as in production.
	//	"full-default"  the default and knowledge-update types return the
	//	                whole reply; the other types are unchanged.
	//	"off"           every type returns the whole reply.
	//	"bullets"       as production, except that a default-rule reply
	//	                whose answer opens with a "- ", "* " or "• "
	//	                bullet list is kept whole (ExtractAnswerBullets);
	//	                production keeps only its first bullet.
	Extract string `json:"extract,omitempty"`

	// PromptWriter "reader" replaces the type-specific reader prompt: the
	// reader model first writes instructions for the question (one extra
	// call that sees the question, not the context), and the answering
	// prompt carries them. An empty or failed first call falls back to
	// the production prompt.
	PromptWriter string `json:"prompt_writer,omitempty"`

	// NoAntiRefusal removes antiRefusalClause, both paragraphs, from the
	// reader prompt. Nothing else in the prompt changes.
	NoAntiRefusal bool `json:"no_anti_refusal,omitempty"`

	// NoDoesSay removes one sentence from antiRefusalClause: the part of
	// the unsupported-premise exception that asks the reader to list what
	// the context does say about the topic after saying the detail was not
	// mentioned. The reader still says the detail was not mentioned.
	NoDoesSay bool `json:"no_does_say,omitempty"`

	// Assemble rewrites the second paragraph of antiRefusalClause, the
	// unsupported-premise exception that tells the reader not to assemble a
	// count, total, duration, date or name from records: AssembleNarrow
	// replaces it with a narrower exception (only an input the user never
	// stated is missing; stated inputs are combined), AssembleScoped
	// replaces it with a premise check first (if the thing asked about is
	// absent, say so and stop; if present, combine stated inputs), and
	// AssembleDrop removes it. "" is production. Not combined with NoDoesSay or NoAntiRefusal.
	Assemble string `json:"assemble,omitempty"`

	// ScopeInIndex, when non-nil, is the caller's project scope applied
	// inside retrieval: every Recall Ask makes takes its candidates and its
	// top-N cut from facts with a membership in one of these projects only
	// (db.RecallExperiment.Scope), instead of from the whole store with
	// the caller's filter dropping out-of-scope facts afterwards. The
	// caller's filter still runs. It should name the same projects that
	// filter keeps; nothing checks that. nil is production.
	ScopeInIndex []string `json:"scope_in_index,omitempty"`

	// FusionWeights makes the user boost and the read-time down-weighting
	// act when Recall fuses the index rankings by rank (the embedding index
	// on) as they act under score fusion: "lists" applies them to each
	// index's order before the merge, "fused" multiplies the fused score of
	// a user fact by the boost after it (db.RecallExperiment.FusionWeights).
	// "" is production.
	FusionWeights string `json:"fusion_weights,omitempty"`

	// The fields below each switch off one of retrieval's special rules,
	// for an ablation study; Ablate sets them from a list of names.
	//
	// NoToolDemotion scores tool-output facts as substantive ones (the
	// read-time factor 0.25 buildDownweight gives them for synthesis-type
	// questions becomes 1). NoEchoDemotion does the same for past-answer
	// echoes and harness boilerplate (0.1 for every type). With both set
	// Ask passes no Downweight at all, as SHMEM_QA_DOWNWEIGHT=off does, so
	// Recall's candidate pool is no longer widened for it either.
	NoToolDemotion bool `json:"no_tool_demotion,omitempty"`
	NoEchoDemotion bool `json:"no_echo_demotion,omitempty"`
	// NoTemporalExpansion and NoFloorPad pass through to Recall
	// (db.RecallExperiment).
	NoTemporalExpansion bool `json:"no_temporal_expansion,omitempty"`
	NoFloorPad          bool `json:"no_floor_pad,omitempty"`
	// OneBudget gives every routed question type the synthesis budget
	// (maxFactsSynthesis) in place of the per-type budgets. An explicit
	// caller budget and SHMEM_QA_MAX_FACTS still win.
	OneBudget bool `json:"one_budget,omitempty"`

	// ToolFactor, in (0, 1], replaces the read-time factor 0.25 that
	// buildDownweight gives tool-output facts for synthesis-type
	// questions; types that do not demote tool output keep 1, and
	// NoToolDemotion still wins. 0 is production. Under WeightedPool the
	// same factor also chooses which facts enter the candidate pool.
	ToolFactor float64 `json:"tool_factor,omitempty"`

	// FactTokenCap (> 0) caps the estimated tokens one fact may take in
	// the reader's context, in place of half the context budget (the
	// smaller of the two applies). A longer fact is cut to its
	// question-relevant passages (SelectRelevantSlice), as an oversized
	// fact is today. 0 is production.
	FactTokenCap int `json:"fact_token_cap,omitempty"`

	// ContextBudget (> 0) replaces the reader's context budget, the
	// estimated tokens of facts Ask may send (production: 150,000 less any
	// output limit above 2,048), when it is smaller. Facts past it are
	// dropped from the tail as today, and the per-fact share (half the
	// budget, or FactTokenCap) follows the smaller budget. 0 is production.
	ContextBudget int `json:"context_budget,omitempty"`

	// FrontIDs, when set, moves these facts to the front of the list the
	// context budget fills, in their own rank order, ahead of the rest in
	// theirs: an answer-key upper bound for a reranker, which a caller
	// fills from labels. Only the order the budget fills in changes; no
	// fact enters the list, and the facts that fit are formatted as today.
	FrontIDs []types.FactID `json:"front_ids,omitempty"`

	// OnlyIDs, when set, replaces the retrieved facts with exactly these
	// facts, in this order, before the context budget fills: an answer-key
	// upper bound in which the reader sees only the facts the caller chose.
	// Ids missing from the store are skipped.
	OnlyIDs []types.FactID `json:"only_ids,omitempty"`

	// ConcisePrompt builds the reader prompt with concise=true, the form the
	// benchmark harnesses' fixed path uses, instead of the chat path's
	// concise=false.
	ConcisePrompt bool `json:"concise_prompt,omitempty"`

	// Recency favours newer facts, for the questions RecencyDetect selects
	// (every question when it is false):
	//
	//	""        off (production).
	//	"lift"    every Recall multiplies each candidate's score by
	//	          db.RecencyLift(age, RecencyHalfLife), the age measured
	//	          from the question's time (db.RecallExperiment.
	//	          RecencyHalfLife).
	//	"expand"  the unfiltered recall becomes a search that starts in the
	//	          newest stretch of time and widens (expandingRecall): one
	//	          recall per window in RecencyWindows, newest window first,
	//	          each adding the facts it matched that the narrower ones did
	//	          not, until they fill the fact budget; then the unfiltered
	//	          recall fills what is left. A question that carries its own
	//	          time window keeps it.
	//	"expand-topic"
	//	          as "expand", but the window recalls search for the
	//	          question's topic (RecentWorkTopic: the question without the
	//	          cue phrase), so a window holds facts on that topic rather
	//	          than whatever is newest. With no topic left, as "expand".
	//	          The unfiltered recall still searches the whole question.
	//	"expand-partial"
	//	          as "expand", but the windows fill at most the first
	//	          RecencyPartialPlaces places; the unfiltered recall fills
	//	          every place after them.
	//	"expand-topic-partial"
	//	          both of the above.
	//	"topic"   no recency: the normal recalls search for the question's
	//	          topic (RecentWorkTopic) in place of the whole question. A
	//	          control for the "-topic" forms.
	Recency string `json:"recency,omitempty"`
	// RecencyHalfLife is the "lift" half-life; it must be > 0 under
	// "lift".
	RecencyHalfLife time.Duration `json:"recency_half_life,omitempty"`
	// RecencyDetect limits Recency to questions about recent work, as
	// DetectRecentWork reads them; the router records the decision in
	// QuestionTarget.RecentWork.
	RecencyDetect bool `json:"recency_detect,omitempty"`

	// Location favours facts captured in the asker's repository and branch
	// (db.RecallExperiment.Location); every Recall Ask makes carries it.
	// nil is production.
	Location *db.LocationPrior `json:"location,omitempty"`
}

// Recency values.
const (
	RecencyLift               = "lift"
	RecencyExpand             = "expand"
	RecencyExpandTopic        = "expand-topic"
	RecencyExpandPartial      = "expand-partial"
	RecencyExpandTopicPartial = "expand-topic-partial"
	RecencyTopic              = "topic"
)

// RecencyPartialPlaces is how many of the first places sent to the reader
// the windows may fill under the "-partial" forms.
const RecencyPartialPlaces = 10

// recencyExpands reports whether mode runs the expanding window search,
// whether its windows search the topic, and whether they fill only the
// first RecencyPartialPlaces places.
func recencyExpands(mode string) (expands, topic, partial bool) {
	switch mode {
	case RecencyExpand:
		return true, false, false
	case RecencyExpandTopic:
		return true, true, false
	case RecencyExpandPartial:
		return true, false, true
	case RecencyExpandTopicPartial:
		return true, true, true
	}
	return false, false, false
}

// RecencyWindows are the "expand" windows, newest stretch first. The last
// recall, over everything, is the unfiltered one.
var RecencyWindows = []time.Duration{
	time.Hour, 6 * time.Hour, 24 * time.Hour, 3 * 24 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour,
}

// recencyFor returns e's Recency mode for a question routed to t: "" when
// e sets none, or when RecencyDetect is set and t is not about recent work.
func (e *Experiment) recencyFor(t QuestionTarget) string {
	if e == nil || (e.RecencyDetect && !t.RecentWork) {
		return ""
	}
	return e.Recency
}

// recentWorkCue is the phrase DetectRecentWork looks for: a question that
// asks what was done last, rather than about a named topic. One phrase:
// "last thing" and "worked on" / "working on" were cues too, and dropping
// either lost no recent-work question in development.
var recentWorkCue = regexp.MustCompile(`(?i)\bwhat was the last\b`)

// DetectRecentWork reports whether question asks about recent work ("what
// was the last thing we worked on"), by recentWorkCue. It is the gate
// Experiment.RecencyDetect applies; exported so harnesses can report how
// often it fires.
func DetectRecentWork(question string) bool {
	return recentWorkCue.MatchString(question)
}

// RecentWorkTopic returns question with recentWorkCue removed and spaces
// collapsed: the topic a recent-work question names. "" when no letter or
// digit is left.
func RecentWorkTopic(question string) string {
	rest := strings.Join(strings.Fields(recentWorkCue.ReplaceAllString(question, " ")), " ")
	if !strings.ContainsFunc(rest, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	return rest
}

// Ablation names, for Ablate.
const (
	AblateToolDemotion = "tool-demotion" // NoToolDemotion
	AblateEchoDemotion = "echo-demotion" // NoEchoDemotion
	AblateExpansion    = "expansion"     // NoTemporalExpansion
	AblateFloorPad     = "floor-pad"     // NoFloorPad
	AblateTypeBudgets  = "type-budgets"  // OneBudget
	AblateRecency      = "recency"       // NoRecency
	AblateTimeFilter   = "time-filter"   // TimeFilter "off"
	AblateFullScan     = "full-scan"     // CappedPath
)

// Ablate switches off the rules named in list, a comma-separated list of
// the Ablate* names. Spaces around a name are ignored; an unknown name is
// an error and leaves e unchanged.
func (e *Experiment) Ablate(list string) error {
	c := *e
	for _, name := range strings.Split(list, ",") {
		switch strings.TrimSpace(name) {
		case AblateToolDemotion:
			c.NoToolDemotion = true
		case AblateEchoDemotion:
			c.NoEchoDemotion = true
		case AblateExpansion:
			c.NoTemporalExpansion = true
		case AblateFloorPad:
			c.NoFloorPad = true
		case AblateTypeBudgets:
			c.OneBudget = true
		case AblateRecency:
			c.NoRecency = true
		case AblateTimeFilter:
			c.TimeFilter = "off"
		case AblateFullScan:
			c.CappedPath = true
		default:
			return fmt.Errorf("unknown ablation %q", name)
		}
	}
	*e = c
	return nil
}

// downweight is buildDownweight(qt) with the demotions e switches off
// set to 1, the tool demotion set to ToolFactor when given, and nil when
// both demotions are off.
func (e *Experiment) downweight(qt QuestionType) func(types.Fact) float64 {
	dw := buildDownweight(qt)
	if e == nil || dw == nil || (!e.NoToolDemotion && !e.NoEchoDemotion && e.ToolFactor <= 0) {
		return dw
	}
	if e.NoToolDemotion && e.NoEchoDemotion {
		return nil
	}
	return func(f types.Fact) float64 {
		switch classifyFactSignal(f) {
		case signalToolCapture:
			if e.NoToolDemotion {
				return 1
			}
			if w := dw(f); e.ToolFactor > 0 && w < 1 {
				return e.ToolFactor
			}
		case signalSelfAnswer, signalBoilerplate:
			if e.NoEchoDemotion {
				return 1
			}
		}
		return dw(f)
	}
}

// perFactTokens is the most estimated tokens one fact may take in a
// context budget of budget tokens: half the budget, or FactTokenCap when
// that is smaller.
func (e *Experiment) perFactTokens(budget int) int {
	n := budget / 2
	if e != nil && e.FactTokenCap > 0 && e.FactTokenCap < n {
		n = e.FactTokenCap
	}
	return n
}

// contextBudget is the reader's context budget: budget, or ContextBudget
// when that is smaller.
func (e *Experiment) contextBudget(budget int) int {
	if e != nil && e.ContextBudget > 0 && e.ContextBudget < budget {
		return e.ContextBudget
	}
	return budget
}

// frontFirst returns facts with those in FrontIDs first, each group in
// its existing order; facts itself when FrontIDs is empty.
func (e *Experiment) frontFirst(facts []types.Fact) []types.Fact {
	if e == nil || len(e.FrontIDs) == 0 {
		return facts
	}
	front := make(map[types.FactID]bool, len(e.FrontIDs))
	for _, id := range e.FrontIDs {
		front[id] = true
	}
	out := make([]types.Fact, 0, len(facts))
	for _, f := range facts {
		if front[f.ID] {
			out = append(out, f)
		}
	}
	for _, f := range facts {
		if !front[f.ID] {
			out = append(out, f)
		}
	}
	return out
}

// budgetType is the question type that sets the fact budget: qt, or the
// default type under OneBudget.
func (e *Experiment) budgetType(qt QuestionType) QuestionType {
	if e != nil && e.OneBudget {
		return QuestionDefault
	}
	return qt
}

// doesSaySentence and doesSayReplacement are the text NoDoesSay swaps.
const (
	doesSaySentence    = "Say plainly that the information was not mentioned, then state what the context DOES say about the topic."
	doesSayReplacement = "Say plainly that the information was not mentioned."
)

// Assemble values.
const (
	AssembleNarrow = "narrow"
	AssembleDrop   = "drop"
	AssembleScoped = "scoped"
)

// assembleParagraph is antiRefusalClause's second paragraph, the text
// Assemble rewrites; assembleNarrowParagraph replaces it under
// AssembleNarrow.
const (
	assembleParagraph       = "The exception is a question about the user's own history whose premise the context does not support. If it asks for a specific detail about them that they never stated — a count, a total, a duration, a date, a name — do not assemble one by adding up, averaging, or combining records that were not presented as parts of it. Say plainly that the information was not mentioned, then state what the context DOES say about the topic. This applies only to facts that would have had to come from the user; a question answerable from general knowledge is not an unsupported premise, and you should simply answer it."
	assembleNarrowParagraph = "The exception is a question about the user's own history that needs something the context never gives: a thing, event or person the user never mentioned, or a number the answer depends on that the user never stated. Then say plainly that it was not mentioned, and state what the context does say. When the records do state every input the answer needs, even across different conversations, combine them: add, subtract, multiply or count, and show the parts. This applies only to facts that would have had to come from the user; a question answerable from general knowledge is not an unsupported premise, and you should simply answer it."
	assembleScopedParagraph = "First check whether the thing the question asks about (the event, item, person, or number) appears in the context. If it does not, the question rests on a premise the context does not support: say plainly that it was not mentioned, state what the context does say, and stop. Do not answer about a similar or nearby thing instead, and do not compute a value for it. If the thing does appear, and the records state every input the answer needs, even across different conversations, combine them: add, subtract, multiply or count, and show the parts. This applies only to facts that would have had to come from the user; a question answerable from general knowledge is not an unsupported premise, and you should simply answer it."
)

// ParseAssemble checks an Assemble setting: "", AssembleNarrow or
// AssembleDrop.
func ParseAssemble(v string) (string, error) {
	switch v = strings.TrimSpace(v); v {
	case "", AssembleNarrow, AssembleDrop, AssembleScoped:
		return v, nil
	}
	return "", fmt.Errorf("assemble %q: want %q, %q or %q", v, AssembleNarrow, AssembleDrop, AssembleScoped)
}

// assembleRewrite applies an Assemble setting to a reader prompt:
// AssembleNarrow swaps the exception paragraph, AssembleDrop removes it with
// the blank line before it. A prompt without the paragraph is unchanged.
func assembleRewrite(prompt, mode string) string {
	switch mode {
	case AssembleNarrow:
		return strings.Replace(prompt, assembleParagraph, assembleNarrowParagraph, 1)
	case AssembleScoped:
		return strings.Replace(prompt, assembleParagraph, assembleScopedParagraph, 1)
	case AssembleDrop:
		return strings.Replace(prompt, "\n\n"+assembleParagraph, "", 1)
	}
	return prompt
}

// stripAntiRefusal returns the reader prompt without antiRefusalClause
// under NoAntiRefusal, without the DOES-say sentence under NoDoesSay, and
// the prompt unchanged otherwise.
func (e *Experiment) stripAntiRefusal(prompt string) string {
	if e != nil && e.Assemble != "" {
		prompt = assembleRewrite(prompt, e.Assemble)
	}
	if e != nil && e.NoDoesSay {
		prompt = strings.Replace(prompt, doesSaySentence, doesSayReplacement, 1)
	}
	if e == nil || !e.NoAntiRefusal {
		return prompt
	}
	if strings.Contains(prompt, antiRefusalClause+"\n") {
		return strings.Replace(prompt, antiRefusalClause+"\n", "", 1)
	}
	return strings.Replace(prompt, antiRefusalClause, "", 1)
}

// Extract values. ExtractFullDefault changes only the default rule, which
// keeps one line of a multi-line answer; ExtractOff skips extraction for
// every type; ExtractListBullets keeps a bullet-list answer whole under the
// default rule.
const (
	ExtractFullDefault = "full-default"
	ExtractOff         = "off"
	ExtractListBullets = "bullets"
)

// PromptWriterReader has the reader model write its own instructions.
const PromptWriterReader = "reader"

// extractAnswer is ExtractAnswer under the experiment's Extract setting.
// Ask now reads Experiment.router instead; this is kept as the reference
// the router parity tests (router_test.go) hold the router to.
func (e *Experiment) extractAnswer(response string, qt QuestionType) string {
	if e != nil {
		switch {
		case e.Extract == ExtractOff,
			e.Extract == ExtractFullDefault && qt != QuestionPreference && qt != QuestionTemporal && qt != QuestionAggregative:
			return strings.TrimSpace(response)
		}
	}
	return ExtractAnswer(response, qt)
}

// instructionWriterPrompt asks the reader model for instructions fitted to
// one question. It sees the question and the date, not the context.
func instructionWriterPrompt(question, today string) string {
	dateLine := ""
	if today != "" {
		dateLine = "Today's date is " + today + ".\n"
	}
	return `An assistant will answer the question below from records retrieved out of a user's stored conversation history. Each record carries a date; the records may come from many conversations, and some may be outdated, repeated, or unrelated.

Write the instructions the assistant should follow to answer THIS question well. Cover only what matters for this question: what kind of answer it needs, what to look for across the records, how to treat dates, later updates, counts, or conflicting statements if they matter here, and the form the final answer should take.

Do not answer the question. Do not ask for clarification. Reply with the instructions only, as a short numbered list of at most 8 items.

` + dateLine + `Question: ` + question + `
Instructions:`
}

const maxWrittenInstructions = 3000

// buildWrittenPrompt is the default reader prompt with the type-specific
// guidance replaced by instructions the reader model wrote for the question.
func buildWrittenPrompt(question, context, instructions, today string) string {
	dateLine := "\n"
	if today != "" {
		dateLine = fmt.Sprintf("\nToday's date is %s.\n", today)
	}
	return fmt.Sprintf(`Answer the question using the retrieved context below.
%s
%s
%s
Follow these instructions, written for this question:
%s

%s

Context:
%s

Question: %s
Answer:`, attributionClause, irrelevanceClause, dateLine, instructions, antiRefusalClause, context, question)
}

// promptType returns the question type that picks the reader prompt and the
// answer extraction: the production classifier's under KeepPrompts,
// otherwise the retrieval type.
// Ask now reads Experiment.router instead; this is kept as the reference
// the router parity tests (router_test.go) hold the router to.
func (e *Experiment) promptType(question string, retrievalType QuestionType) QuestionType {
	if e != nil && e.KeepPrompts {
		return ClassifyQuestion(question)
	}
	return retrievalType
}

// recallFor returns the db.RecallExperiment for e and a question the
// classifier named classifier typed qt: recall's, plus, when the embedding
// router decided the type, a temporal hint override that is on exactly
// when qt is temporal. nil when nothing differs from production.
// Ask now reads Experiment.router instead; this is kept as the reference
// the router parity tests (router_test.go) hold the router to.
func (e *Experiment) recallFor(qt QuestionType, classifier string) *db.RecallExperiment {
	rx := e.recall()
	if classifier != classifierEmbed {
		return rx
	}
	if rx == nil {
		rx = &db.RecallExperiment{}
	}
	rx.TemporalOverride = true
	if qt == QuestionTemporal {
		rx.TemporalHint = embedTemporalHint
	}
	return rx
}

// recall returns the db.RecallExperiment for e, or nil when none of its
// recall fields is set.
func (e *Experiment) recall() *db.RecallExperiment {
	if e == nil || (e.CandidateLimit <= 0 && !e.NoRecency && !e.CappedPath && !e.DropTimeWords && e.DropCommonFraction <= 0 &&
		!e.NoUserBoost && e.UserBoost <= 0 && !e.UserBoostNoToolStore && e.UserBoostProvenance == "" && e.Fusion == "" && e.RegexSet == "" && e.ScopeInIndex == nil && e.FusionWeights == "" &&
		!e.NoTemporalExpansion && !e.NoFloorPad && !e.WeightedPool && e.Location == nil && e.Hybrid == nil && e.TrigramCand == nil) {
		return nil
	}
	rx := &db.RecallExperiment{
		CandidateLimit:       e.CandidateLimit,
		NoRecency:            e.NoRecency,
		CappedPath:           e.CappedPath,
		DropTimeWords:        e.DropTimeWords,
		DropCommonFraction:   e.DropCommonFraction,
		NoUserBoost:          e.NoUserBoost,
		UserBoost:            e.UserBoost,
		Fusion:               e.Fusion,
		UserBoostNoToolStore: e.UserBoostNoToolStore,
		UserBoostProvenance:  e.UserBoostProvenance,
		RegexSet:             e.RegexSet,
		Scope:                e.ScopeInIndex,
		FusionWeights:        e.FusionWeights,
		NoTemporalExpansion:  e.NoTemporalExpansion,
		NoFloorPad:           e.NoFloorPad,
		WeightedPool:         e.WeightedPool,
		Location:             e.Location,
	}
	if e.Hybrid != nil {
		rx.EmbeddingWeight, rx.EmbeddingCandidates = e.Hybrid.Weight, e.Hybrid.Candidates
	}
	if e.TrigramCand != nil {
		rx.TrigramWeight, rx.TrigramCandidates = e.TrigramCand.Weight, e.TrigramCand.Candidates
	}
	if e.DropTimeWords {
		for _, p := range relTimePatterns {
			rx.TimeWordPatterns = append(rx.TimeWordPatterns, p.re)
		}
	}
	return rx
}

// classifier returns the question-type pattern lists for the experiment's
// RegexSet.
func (e *Experiment) classifier() classifierSet {
	if e != nil && e.RegexSet == db.RegexSetReduced {
		return reducedClassifier
	}
	return productionClassifier
}

// classifierRemoved are the sources of the production classifier patterns
// the "reduced" set leaves out, per list. Everything else, including the
// list order and the "how many days" rule, is unchanged.
var classifierRemoved = struct {
	aggregative, temporal, preference, knowledgeUpdate []string
}{
	aggregative: []string{
		`(?i)\bcount\b`,
		`(?i)\ball\s+(?:the|of the)\s+(?:times|things|items|places|books|movies|restaurants)\b`,
		`(?i)^what (?:\w+ )*(?:activities|books|items|events|cities|countries|sports|things|types|symbols|pets|hobbies|martial arts|brands|collectibles?|paintings?|gifts?|places|movies?|restaurants?|songs?|instruments?|classes|subjects|recipes|projects|scripts?|screenplays?)\b`,
		`(?i)^what (?:\w+ ){0,4}has \w+ (?:done|made|bought|read|visited|seen|attended|painted|written|adopted|tried|played|watched|cooked|created|built|planted|sold|collected)\b`,
		`(?i)^which (?:of )?\w+'s\b`,
	},
	temporal: []string{
		`(?i)\b(?:before|after) (?:did|was|were|has|had|I|we|the)\b`,
	},
	preference: []string{
		`(?i)\brecommend\b`,
		`(?i)\bsuggest(?:ion)?s?\b`,
		`(?i)\bfavorite\b`,
		`(?i)\bwhat gift\b`,
		`(?i)\bdo you (?:think|have any)\b`,
		`(?i)\bwhat do you think\b`,
		`(?i)\bany (?:\w+ )?recommendations\b`,
	},
	knowledgeUpdate: []string{
		`(?i)\bcurrent(?:ly)?\b`,
		`(?i)\blatest\b`,
		`(?i)\bstill (?:live|work|use|have|go|do|play|study)\b`,
	},
}

// reducedClassifier is the "reduced" RegexSet: the production lists without
// classifierRemoved. Building it panics at init if a removed source is not
// in its production list, so the two cannot drift apart silently.
var reducedClassifier = classifierSet{
	self:            selfPatterns,
	aggregative:     withoutPatterns(aggregativePatterns, classifierRemoved.aggregative),
	temporal:        withoutPatterns(temporalPatterns, classifierRemoved.temporal),
	preference:      withoutPatterns(preferencePatterns, classifierRemoved.preference),
	knowledgeUpdate: withoutPatterns(knowledgeUpdatePatterns, classifierRemoved.knowledgeUpdate),
}

// withoutPatterns returns list without the patterns whose sources are in
// remove, in order; every source in remove must be present.
func withoutPatterns(list []*regexp.Regexp, remove []string) []*regexp.Regexp {
	drop := make(map[string]bool, len(remove))
	for _, r := range remove {
		drop[r] = true
	}
	var out []*regexp.Regexp
	for _, p := range list {
		if drop[p.String()] {
			delete(drop, p.String())
			continue
		}
		out = append(out, p)
	}
	if len(drop) > 0 {
		panic(fmt.Sprintf("withoutPatterns: %d sources not in the list: %v", len(drop), drop))
	}
	return out
}

const (
	defaultNeighbourTop  = 10
	defaultNeighbourSpan = 1
)

// timePatterns returns the pattern table for the experiment's TimeFilter,
// or nil for "off".
func (e *Experiment) timePatterns() []timePattern {
	if e == nil {
		return relTimePatterns
	}
	switch e.TimeFilter {
	case "narrow":
		return relTimePatternsNarrow
	case "legacy":
		return relTimePatternsLegacy
	case "off":
		return nil
	default:
		return relTimePatterns
	}
}

func (e *Experiment) windowMinFacts() int {
	if e == nil {
		return 0
	}
	return e.WindowMinFacts
}

func (e *Experiment) sessionTurns() func(string, int) []types.FactID {
	if e == nil {
		return nil
	}
	return e.SessionTurns
}

func (e *Experiment) neighbours() (mode string, top, span int) {
	if e == nil || e.Neighbours == "" {
		return "", 0, 0
	}
	top, span = e.NeighbourTop, e.NeighbourSpan
	if top <= 0 {
		top = defaultNeighbourTop
	}
	if span <= 0 {
		span = defaultNeighbourSpan
	}
	return e.Neighbours, top, span
}

// relTimePatternsNarrow is the table that was this branch's "narrow"
// experiment: no window for "today", "recently", or "just", and "in the last
// week" read as the last seven days. Core adopted exactly that as the default
// in v0.3.34, so the two tables are now the same and the "narrow" arm equals
// "default". The name stays so earlier arm lists still run.
var relTimePatternsNarrow = relTimePatterns

// relTimePatternsLegacy is the default table as it stood before v0.3.34. It
// keeps the numbers measured before that release reproducible on this
// branch. Against today's default it adds two entries and drops one:
//
//	today                   [-24 h, now]   added back, after "last|past hour"
//	recently|just now|just  [-1 h, now]    added back, before "N minutes ago"
//	in the last|past week   removed, so "in the last week" falls through to
//	                        "last week" and reads as [-14 d, -7 d]
var relTimePatternsLegacy = func() []timePattern {
	var out []timePattern
	for _, p := range relTimePatterns {
		switch p.re.String() {
		case reYesterdaySrc:
			out = append(out, timePattern{reToday, func(_ []string) (time.Duration, time.Duration) {
				return 24 * time.Hour, 0
			}})
		case reInTheLastWeekSrc:
			continue
		case reMinutesAgoSrc:
			out = append(out, timePattern{reRecently, func(_ []string) (time.Duration, time.Duration) {
				return time.Hour, 0
			}})
		}
		out = append(out, p)
	}
	return out
}()

// Sources of the default-table patterns the legacy table is built around.
const (
	reYesterdaySrc     = `(?i)\byesterday\b`
	reInTheLastWeekSrc = `(?i)\bin the (?:last|past) week\b`
	reMinutesAgoSrc    = `(?i)\b(\d+)\s*minutes? ago\b`
)

var (
	reToday    = regexp.MustCompile(`(?i)\btoday\b`)
	reRecently = regexp.MustCompile(`(?i)\b(?:recently|just now|just)\b`)
)

// expandNeighbours places the neighbours of each of the first top facts
// directly after it, and cuts the list back to its original length.
//
// Ported from an earlier experiment (SHMEM_QA_MECH=neighbors). For each
// anchor, in rank order: the neighbours before it (earliest first), then
// those after it, are appended right behind the anchor, skipping any fact
// already in the list (wherever it is; it is not moved) or rejected by keep.
// Anchors are only the original top facts, never added neighbours. Every
// insertion pushes the original facts below it down one place, and the
// final cut to len(facts) drops the lowest-ranked originals, so the list
// never grows past the budget the recall was cut to.
//
// mode "time" takes the span facts on each side in the store's global time
// order (store.Neighbors: ordered by timestamp, then insertion), with no
// session check. mode "session" takes the facts with the anchor's
// session_id whose turn_idx is within span of the anchor's (excluding the
// anchor's own turn_idx), ordered by turn_idx; an anchor without both
// metadata keys gets none. Without lookup, that is a metadata scan of the
// whole store per anchor (no index on session_id), fine for an experiment
// on small stores and slow on large ones; lookup (Experiment.SessionTurns)
// answers it from a map instead.
//
// Returns the new list and how many neighbours it added (before the cut).
func expandNeighbours(s *store.FactStore, facts []types.Fact, mode string, top, span int, keep func(types.Fact) bool, lookup func(string, int) []types.FactID) ([]types.Fact, int) {
	if len(facts) == 0 || top <= 0 || span <= 0 {
		return facts, 0
	}
	present := make(map[types.FactID]bool, len(facts))
	for _, f := range facts {
		present[f.ID] = true
	}
	out := make([]types.Fact, 0, len(facts)+top*2*span)
	added := 0
	for i, f := range facts {
		out = append(out, f)
		if i >= top {
			continue
		}
		var got []types.Fact
		switch mode {
		case "time":
			got = timeNeighbours(s, f, span, present)
		case "session":
			got = sessionNeighbours(s, f, span, lookup)
		}
		for _, n := range got {
			if present[n.ID] || (keep != nil && !keep(n)) {
				continue
			}
			present[n.ID] = true
			out = append(out, n)
			added++
		}
	}
	if len(out) > len(facts) {
		out = out[:len(facts)]
	}
	return out, added
}

// timeNeighbours returns the span facts before and after f in the store's
// time order, earliest first, skipping those already present.
func timeNeighbours(s *store.FactStore, f types.Fact, span int, present map[types.FactID]bool) []types.Fact {
	ids, err := s.Neighbors(f.ID, span)
	if err != nil || len(ids) == 0 {
		return nil
	}
	var fresh []types.FactID
	for _, id := range ids {
		if id != f.ID && !present[id] {
			fresh = append(fresh, id)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	got, err := s.GetMany(fresh)
	if err != nil {
		return nil
	}
	return got
}

// sessionNeighbours returns the facts of f's session whose turn_idx is
// within span of f's, other than f's own turn, ordered by turn_idx.
func sessionNeighbours(s *store.FactStore, f types.Fact, span int, lookup func(string, int) []types.FactID) []types.Fact {
	sid := f.Metadata["session_id"]
	ti, err := strconv.Atoi(f.Metadata["turn_idx"])
	if sid == "" || err != nil {
		return nil
	}
	var turns []string
	var ids []types.FactID
	for d := -span; d <= span; d++ {
		if d != 0 && ti+d >= 0 {
			turns = append(turns, strconv.Itoa(ti+d))
			if lookup != nil {
				ids = append(ids, lookup(sid, ti+d)...)
			}
		}
	}
	if len(turns) == 0 {
		return nil
	}
	var got []types.Fact
	if lookup != nil {
		got, err = s.GetMany(ids)
	} else {
		got, err = s.AllMatchingMeta(types.MetaFilter{"session_id": {sid}, "turn_idx": turns})
	}
	if err != nil {
		return nil
	}
	turnOf := func(x types.Fact) int { n, _ := strconv.Atoi(x.Metadata["turn_idx"]); return n }
	sort.SliceStable(got, func(a, b int) bool { return turnOf(got[a]) < turnOf(got[b]) })
	return got
}

// mergeWindowFirst returns the windowed facts, then the unfiltered ones not
// already among them, in order.
func mergeWindowFirst(windowed, unfiltered []types.Fact) []types.Fact {
	seen := make(map[types.FactID]bool, len(windowed)+len(unfiltered))
	out := make([]types.Fact, 0, len(windowed)+len(unfiltered))
	for _, fs := range [][]types.Fact{windowed, unfiltered} {
		for _, f := range fs {
			if !seen[f.ID] {
				seen[f.ID] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// concisePrompt reports whether Ask builds the concise reader prompt.
func (e *Experiment) concisePrompt() bool { return e != nil && e.ConcisePrompt }
