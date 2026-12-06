package qa

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/agentnote"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Env vars consumed by Pipeline.Ask. Centralized so the doc/lookup story
// is one grep.
const (
	// envMaxFactsOverride, when set to a positive integer, replaces the
	// caller-supplied maxFacts before retrieval. Wins over class-aware
	// routing too — operators and benchmark harnesses keep a single
	// "force the cap to N" knob regardless of classifier verdict.
	envMaxFactsOverride = "SHMEM_QA_MAX_FACTS"

	// envVerbose, when set to any non-empty value, surfaces the routing
	// decision (classifier verdict + chosen maxFacts) on stderr. Useful
	// for debugging "why didn't shmem cite anything for X?" without
	// adding per-line instrumentation to call sites.
	envVerbose = "SHMEM_VERBOSE"
)

// Retrieval fact budget, keyed on QuestionType (the shape of the answer),
// NOT on the memory-need verdict. This is the fix for a design conflation:
// the old routing set the cap from QueryClass (memory-needed → 8), so a
// synthesis / "what do you know about me" question — which is memory-needed
// AND wants to aggregate diffuse evidence across the whole history — got
// clamped to 8 facts and starved by construction. Now the QueryClass verdict
// only decides whether to retrieve at all (memory-irrelevant → skip); the
// QuestionType decides how many facts.
//
// Synthesis-leaning types get a generous budget bounded by the downstream
// 150K-token context budget (which is the real ceiling); point-lookup types
// stay tight (extra facts are noise there). The old 8/20 came from an A/B run
// WITHOUT read-time noise down-weighting; with down-weighting demoting
// tool/self-answer noise, a larger synthesis budget surfaces signal rather
// than noise.
//
// These were marked provisional pending a LongMemEval recalibration sweep.
// That sweep ran 2026-10 against the long-haystack corpus: for each question
// type, the smallest budget at which 95% of questions have ALL their gold
// evidence inside the budget.
//
//	single-session-user         8     knowledge-update   19
//	single-session-assistant   26     temporal-reasoning 81
//	single-session-preference  99     multi-session     107
//
// Synthesis at 120 was already right. Temporal at 40 was starving its own
// questions — they need roughly twice that, and below it the evidence is
// missing before the reader ever sees it. Knowledge-update was marginally
// short; it stays the tightest budget deliberately, because it is the one
// type where extra facts measurably HURT (superseded values compete with
// current ones), which is why raising it only to 25 took that type from
// 83.3% to 95.8% on the calibration set while the arm that sent the entire
// transcript scored worst of all on it.
const (
	maxFactsSynthesis = 120 // aggregative / preference / default — token budget binds
	maxFactsTemporal  = 85  // temporal — measured 81 for 95% evidence coverage
	maxFactsPoint     = 25  // knowledge-update — measured 19; stays tight, extra facts are noise
)

// shapeBudget picks the retrieval cap: the caller's number when they
// actually chose one, the shape-derived budget otherwise.
//
// Note this honors an explicit value in BOTH directions — a caller asking
// for 5 gets 5, not the 120 the shape would have picked. Clamping upward
// only ("never give them less than the tuned budget") was considered and
// rejected: it is the same silent override this fixes, just in one
// direction, and it would leave `--max-facts 5` quietly serving 120.
func shapeBudget(qt QuestionType, callerMaxFacts int, explicit bool) int {
	if explicit && callerMaxFacts > 0 {
		return callerMaxFacts
	}
	return budgetForQuestionType(qt)
}

// budgetForQuestionType returns the provisional fact budget for a question's
// answer shape. See the constants above.
func budgetForQuestionType(qt QuestionType) int {
	switch qt {
	case QuestionTemporal:
		return maxFactsTemporal
	case QuestionKnowledgeUpdate:
		return maxFactsPoint
	default: // aggregative, preference, default → synthesis
		return maxFactsSynthesis
	}
}

// normalizeForPromptMatch lowercases s, collapses whitespace runs to a
// single space, and trims leading/trailing whitespace and trailing
// terminal punctuation (?.!,;:). Used to detect "the retrieved fact is
// the user's question verbatim" so we can drop it from the QA context.
//
// Exact-after-normalize is a deliberately tight first cut: a fact that
// contains the prompt plus other text is still useful context and must
// not match.
func normalizeForPromptMatch(s string) string {
	s = strings.ToLower(s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, "?.!,;: \t\n\r")
	s = strings.TrimSpace(s)
	return s
}

// Result holds the output of a grounded QA query.
type Result struct {
	Answer       string
	RawResponse  string // unprocessed LLM output (preserves formatting)
	QuestionType QuestionType
	// Target is the router's full decision for the question (QuestionType
	// is its RetrievalType).
	Target         QuestionTarget
	FactsConsulted int
	// FactIDs lists the IDs of the facts that were actually fed to the
	// LLM (post-filter, post-context-budget trim). Populated so callers
	// can log per-fact retrieval telemetry without having to re-run the
	// recall. Order matches the order facts were inserted into the
	// prompt (relevance-ordered from Recall).
	FactIDs []string
	// Citations lists the facts the answer cites, numbered as the
	// answer's [n] markers number them (1..n, in order of first
	// appearance). A subset of FactIDs; empty when nothing was cited.
	Citations []Citation
	// MarkedResponse is RawResponse with its citations as ⟦n⟧ rather
	// than [n], for renderers that link them: unlike [n], ⟦n⟧ never
	// occurs in ordinary answer text.
	MarkedResponse string
	RetrievalMs    float64
	SynthesisMs    float64
	// Truncated reports that synthesis stopped at the QA LLM's
	// output-token limit. Answer and RawResponse then end with
	// Completion.TruncationNote, so the cut is visible wherever they are
	// shown.
	Truncated bool
	// FactsDropped counts retrieved facts left out because the context
	// budget was full; FactsExcerpted counts facts cut down to their
	// question-relevant excerpts to fit it. When either is non-zero,
	// Answer and RawResponse end with TrimNote, so an answer drawn from
	// part of the evidence says so wherever it is shown.
	FactsDropped   int
	FactsExcerpted int
}

// TrimNote is appended to an answer whose evidence was cut to fit the
// context budget, or "" when none was. It opens with agentnote.TrimPrefix
// so a capture hook strips it before saving the answer as a fact.
func (r Result) TrimNote() string {
	var parts []string
	if r.FactsDropped > 0 {
		verb := "were"
		if r.FactsDropped == 1 {
			verb = "was"
		}
		parts = append(parts, fmt.Sprintf("%d of %d retrieved facts %s left out",
			r.FactsDropped, r.FactsConsulted+r.FactsDropped, verb))
	}
	if r.FactsExcerpted == 1 {
		parts = append(parts, "1 long fact was cut to an excerpt")
	} else if r.FactsExcerpted > 1 {
		parts = append(parts, fmt.Sprintf("%d long facts were cut to excerpts", r.FactsExcerpted))
	}
	if len(parts) == 0 {
		return ""
	}
	return "\n\n" + agentnote.TrimPrefix + strings.Join(parts, " and ") +
		" to fit the context budget. Ask a narrower question if the missing facts matter.]"
}

// FactFilter is a function that returns true if a fact should be included.
type FactFilter func(types.Fact) bool

// Pipeline orchestrates grounded question-answering over a MemoryDB.
type Pipeline struct {
	DB  *db.MemoryDB
	LLM llm.LLM
}

// NewPipeline creates a new QA pipeline.
// Returns an error if the LLM cannot generate (required for synthesis).
func NewPipeline(memDB *db.MemoryDB, l llm.LLM) (*Pipeline, error) {
	if l == nil || !l.CanGenerate() {
		return nil, fmt.Errorf("ask_memory requires an LLM that supports generation; configure SHMEM_QA_PROVIDER (e.g. anthropic) and ensure credentials are set")
	}
	return &Pipeline{DB: memDB, LLM: l}, nil
}

// resolveMaxFacts applies the SHMEM_QA_MAX_FACTS runtime override on top
// of whatever maxFacts the caller (or the class-aware routing) decided.
// Invalid values fall back to the input value and surface a warn — fail
// loud, not silent. The override exists so the agent-PMF A/B harness and
// any operator who wants a fixed cap can pin a single number from the
// outside without recompiling.
func resolveMaxFacts(in int) int {
	v := os.Getenv(envMaxFactsOverride)
	if v == "" {
		return in
	}
	mf, err := strconv.Atoi(v)
	if err != nil || mf <= 0 {
		warn.Warnf("config", "%s=%q is not a positive integer; ignoring", envMaxFactsOverride, v)
		return in
	}
	return mf
}

// routeMaxFacts picks the retrieval cap. Returns the maxFacts to use.
//
// Order of precedence:
//  1. SHMEM_QA_MAX_FACTS — operator override; wins over everything.
//  2. An explicitly-supplied caller value — the user named a number.
//  3. The question's answer shape (budgetForQuestionType).
//
// No LLM call, no network, no failure mode. This used to front every ask
// with a "would memory help?" classification whose only remaining effect
// was to skip retrieval entirely on a memory-irrelevant verdict; that gate
// was removed in #320.
//
// QuestionType drives the budget by default. That is regex-derived
// (ClassifyQuestion) and costs nothing. But it is a DEFAULT, not a
// correction to apply to a number the caller chose: before this, a user
// passing --max-facts 150 against a 79,523-fact corpus silently got 120,
// and a knowledge-update question got 12, with no indication the argument
// had been discarded. After #320 removed the gate, callerMaxFacts was
// accepted and then ignored outright.
func (p *Pipeline) routeMaxFacts(questionType QuestionType, callerMaxFacts int, explicit bool) int {
	if v := os.Getenv(envMaxFactsOverride); v != "" {
		mf, err := strconv.Atoi(v)
		if err != nil || mf <= 0 {
			warn.Warnf("config", "%s=%q is not a positive integer; ignoring", envMaxFactsOverride, v)
		} else {
			return mf
		}
	}
	return shapeBudget(questionType, callerMaxFacts, explicit)
}

// extractTimeFilter extracts relative time references from a question and
// returns a RecallOptions with the inferred Since/Before bounds.
// Examples: "in the last hour" → since=now-1h, "yesterday" → since=now-48h, before=now-24h.
// The first matching entry wins. "recently", "just", and "today" set no
// window on purpose: they usually mean a span far wider than an hour or a
// day, and a window that holds any fact skips the unfiltered fallback.
type timePattern struct {
	re       *regexp.Regexp
	duration func([]string) (since, before time.Duration) // relative to now
}

var relTimePatterns = []timePattern{
	{regexp.MustCompile(`(?i)\b(?:in the )?last (\d+)\s*minutes?\b`), func(m []string) (time.Duration, time.Duration) {
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n) * time.Minute, 0
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?last (\d+)\s*hours?\b`), func(m []string) (time.Duration, time.Duration) {
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n) * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?last (\d+)\s*days?\b`), func(m []string) (time.Duration, time.Duration) {
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n) * 24 * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?last (\d+)\s*weeks?\b`), func(m []string) (time.Duration, time.Duration) {
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n) * 7 * 24 * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?(?:last|past) hour\b`), func(_ []string) (time.Duration, time.Duration) {
		return time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\byesterday\b`), func(_ []string) (time.Duration, time.Duration) {
		return 48 * time.Hour, 24 * time.Hour
	}},
	// Before "last week", which would otherwise read "in the last week"
	// as the week before this one.
	{regexp.MustCompile(`(?i)\bin the (?:last|past) week\b`), func(_ []string) (time.Duration, time.Duration) {
		return 7 * 24 * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\b(?:this|the past) week\b`), func(_ []string) (time.Duration, time.Duration) {
		return 7 * 24 * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\blast week\b`), func(_ []string) (time.Duration, time.Duration) {
		return 14 * 24 * time.Hour, 7 * 24 * time.Hour
	}},
	{regexp.MustCompile(`(?i)\b(?:this|the past) month\b`), func(_ []string) (time.Duration, time.Duration) {
		return 30 * 24 * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\b(\d+)\s*minutes? ago\b`), func(m []string) (time.Duration, time.Duration) {
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n+5) * time.Minute, time.Duration(max(n-5, 0)) * time.Minute
	}},
}

func extractTimeFilter(question string, now time.Time) db.RecallOptions {
	return extractTimeFilterWith(relTimePatterns, question, now)
}

// extractTimeFilterWith is extractTimeFilter over a given pattern table.
func extractTimeFilterWith(patterns []timePattern, question string, now time.Time) db.RecallOptions {
	for _, p := range patterns {
		m := p.re.FindStringSubmatch(question)
		if m != nil {
			sinceDur, beforeDur := p.duration(m)
			var opts db.RecallOptions
			if sinceDur > 0 {
				opts.Since = now.Add(-sinceDur)
			}
			if beforeDur > 0 {
				opts.Before = now.Add(-beforeDur)
			}
			return opts
		}
	}
	return db.RecallOptions{}
}

// TimeFilterTrace says which relative-time pattern extractTimeFilter
// matched (PatternIndex -1 when none did), the text it matched, and the
// window it produced.
type TimeFilterTrace struct {
	PatternIndex int       `json:"pattern_index"`
	Pattern      string    `json:"pattern,omitempty"`
	Matched      string    `json:"matched,omitempty"`
	Since        time.Time `json:"since,omitzero"`
	Before       time.Time `json:"before,omitzero"`
}

// explainTimeFilter mirrors extractTimeFilter and reports which pattern
// decided. Its Since and Before always equal extractTimeFilter's (a test
// holds them together).
func explainTimeFilter(question string, now time.Time) TimeFilterTrace {
	return explainTimeFilterWith(relTimePatterns, question, now)
}

// explainTimeFilterWith is explainTimeFilter over a given pattern table.
func explainTimeFilterWith(patterns []timePattern, question string, now time.Time) TimeFilterTrace {
	for i, p := range patterns {
		m := p.re.FindStringSubmatch(question)
		if m != nil {
			tf := TimeFilterTrace{PatternIndex: i, Pattern: p.re.String(), Matched: m[0]}
			sinceDur, beforeDur := p.duration(m)
			if sinceDur > 0 {
				tf.Since = now.Add(-sinceDur)
			}
			if beforeDur > 0 {
				tf.Before = now.Add(-beforeDur)
			}
			return tf
		}
	}
	return TimeFilterTrace{PatternIndex: -1}
}

// AskOptions holds optional parameters for Pipeline.Ask.
type AskOptions struct {
	// Now overrides the current time for temporal reasoning and time filters.
	// Defaults to time.Now(). Useful for benchmarks (set to question date) and debugging.
	Now time.Time

	// MaxFactsExplicit marks the caller's maxFacts as a deliberate choice
	// rather than a default they never touched.
	//
	// Without this the two are indistinguishable — `--max-facts` carries a
	// cobra default of 150, so the value alone cannot tell you whether the
	// user typed it — and routeMaxFacts replaces the caller's number with a
	// shape-derived budget in either case. A user who asks for 150 facts
	// against a 79,523-fact corpus silently gets 120, and gets no way to
	// find out why. Overriding an argument the user explicitly supplied is
	// wrong independent of what the better number would have been.
	MaxFactsExplicit bool

	// Asker lists the identities that mean "the person asking": the author
	// stamp and, once learned, the account. It lets the synthesis model
	// tell the asker's memories from a teammate's — see FormatContextFor.
	// The last non-empty entry is the name the asker is shown under, so
	// callers list the account after the stamp.
	Asker []string

	// Names gives a person's display name by account ("" when unknown),
	// so answers credit "Dana Ruiz" rather than an account string. Nil
	// means none are known.
	Names func(account string) string

	// Meta restricts the facts the answer is drawn from to those whose
	// metadata matches it (nil = no restriction). Unlike a FactFilter it is
	// applied inside retrieval, so a narrow filter still gets a full set of
	// matching candidates rather than whatever survives of the global top-N.
	Meta types.MetaFilter

	// TrustOwner says facts' OwnerUser is authoritative, as on a server,
	// where it comes from the writer's credentials. A fact another account
	// owns is then a teammate's: its citation names them and its capture
	// provenance stays out of the prompt. Locally only replicas of someone
	// else's space count as a teammate's, since a local OwnerUser is copied
	// from a per-machine author stamp.
	TrustOwner bool

	// ForeignMetadata cuts the metadata of a fact that isn't the asker's
	// (see TrustOwner) to what its audience may see, before the
	// synthesis model reads it: for a read of another account's project.
	// Nil keeps everything but provenance stamps, which are always
	// removed.
	ForeignMetadata func(map[string]string) map[string]string

	// SkipTrimWarning leaves out the stderr warning when facts are trimmed
	// to fit the context budget. For callers that print the answer to the
	// same terminal: the answer already ends with Result.TrimNote.
	SkipTrimWarning bool

	// Trace, when non-nil, is filled with a record of how the question was
	// routed and retrieved (see AskTrace). It does not change the result.
	Trace *AskTrace

	// Experiment selects opt-in retrieval variants for measurement; nil (or
	// a zero value) is production behaviour. See Experiment.
	Experiment *Experiment
}

// Ask answers a question grounded in memory.
//
// Pipeline:
//  1. Route the question to a QuestionTarget (DefaultRouter: the regex
//     classifier, no LLM; the Experiment can select another Router).
//     Every later step that depends on the kind of question reads the
//     target.
//  2. Class-aware retrieval routing — pick the fact-budget (8 for
//     memory-needed / 50 for memory-helpful / skip for memory-irrelevant)
//     or fall through to the caller arg. See routeMaxFacts.
//  3. Extract time filters from question (e.g., "in the last hour")
//  4. Retrieve relevant facts via db.Recall() with time constraints
//  5. Apply optional fact filter (e.g., caller identity); for a
//     self-question, put a sample of the asker's own facts first
//  6. Format facts as structured context
//  7. Build type-specific prompt
//  8. Call LLM for synthesis
//  9. Extract answer from LLM response
func (p *Pipeline) Ask(question string, maxFacts int, filter FactFilter, opts ...AskOptions) (Result, error) {
	now := time.Now()
	explicitMaxFacts := false
	var asker []string
	var names func(string) string
	var meta types.MetaFilter
	skipTrimWarning := false
	var trace *AskTrace
	var exp *Experiment
	trustOwner := false
	var foreignMetadata func(map[string]string) map[string]string
	if len(opts) > 0 {
		trustOwner = opts[0].TrustOwner
		foreignMetadata = opts[0].ForeignMetadata
		names = opts[0].Names
		if !opts[0].Now.IsZero() {
			now = opts[0].Now
		}
		explicitMaxFacts = opts[0].MaxFactsExplicit
		asker = opts[0].Asker
		meta = opts[0].Meta
		skipTrimWarning = opts[0].SkipTrimWarning
		trace = opts[0].Trace
		exp = opts[0].Experiment
	}
	timePatterns := exp.timePatterns()

	target := exp.router().Route(question)
	questionType := target.RetrievalType
	if trace != nil {
		*trace = AskTrace{
			TopK:           trace.TopK,
			Question:       question,
			Now:            now,
			QuestionType:   questionType,
			Classify:       target.Classify,
			CallerMaxFacts: maxFacts,
			Explicit:       explicitMaxFacts,
			TimeFilter:     explainTimeFilterWith(timePatterns, question, now),
			MetaFilter:     !meta.IsZero(),
			FactIDs:        []string{},
		}
		trace.BudgetSource, trace.EnvOverride = budgetSource(maxFacts, explicitMaxFacts)
		if exp != nil {
			e := *exp
			trace.Experiment = &e
		}
		if exp.embedRouter() {
			trace.Classifier = target.Router
			trace.EmbedClassify = target.Embed
		}
		t := target
		trace.Target = &t
	}

	// Retrieval budget: an operator override, an explicitly-supplied
	// caller value, or the question's answer shape. Local and
	// deterministic.
	resolvedMaxFacts := exp.sizeLimit().scaleBudget(p.routeMaxFacts(exp.budgetType(target.RetrievalType), maxFacts, explicitMaxFacts))
	if os.Getenv(envVerbose) != "" {
		fmt.Fprintf(os.Stderr, "shmem: qa routing: type=%s → max_facts=%d\n", questionType, resolvedMaxFacts)
	}

	// Extract time filters from question and try filtered recall first.
	// If the time window returns no results, fall back to unfiltered recall
	// (the time reference was likely narrative, not a wallclock filter).
	timeFilter := extractTimeFilterWith(timePatterns, question, now)

	// Read-time query-aware relevance: demote low-signal facts (captured tool
	// outputs, past-answer echoes, harness boilerplate) for this question type
	// so substantive facts rank into the top-N. nil when the kill switch is
	// set; benchmark callers (direct Recall, no option) are unaffected.
	timeFilter.Downweight = exp.downweight(target.RetrievalType)
	timeFilter.Meta = meta
	timeFilter.Experiment = exp.recallForTarget(target, now)
	if trace != nil {
		trace.ResolvedBudget = resolvedMaxFacts
		trace.DownweightEnabled = timeFilter.Downweight != nil
	}

	// Experiment.Recency: which form applies to this question, and the
	// query the normal recalls search ("topic" searches the question
	// without its cue phrase).
	recency := exp.recencyFor(target)
	expands, windowTopic, partial := recencyExpands(recency)
	recallQ := question
	if recency == RecencyTopic {
		if tq := RecentWorkTopic(question); tq != "" {
			recallQ = tq
		}
	}

	// Experiment.ParentLink: the recalls return the competitors below the
	// cut as well; the list is cut back to the budget after the filter.
	pl := exp.parentLink()
	recallMax := pl.recallDepth(resolvedMaxFacts)
	// Experiment.Rerank: the recalls return at least the N facts it
	// rescores; the list is cut back to recallMax after it.
	rr := exp.rerank()
	if rr != nil && exp.sizeLimit() != nil {
		rr.CostChars = exp.sizeLimit().Chars
	}
	cutDepth := recallMax
	recallMax = rr.recallDepth(recallMax)

	// Experiment.QueryExpansion: the rewrites every recall below also
	// searches.
	qe := exp.queryExpansion()
	var rewrites []string
	if qe != nil {
		rewrites = qe.rewritesFor(p.LLM, question)
		if trace != nil {
			trace.QueryRewrites = len(rewrites)
		}
	}

	t0 := time.Now()
	var recallResult types.RecallResult

	fallbackReason := "no window"
	// backfillWindow is set when the Experiment's WindowMinFacts asks for
	// the unfiltered ranking behind a short windowed result.
	backfillWindow := false
	// usedWindow is set when the ranking came from the time-windowed recall.
	usedWindow := false
	if !timeFilter.Since.IsZero() || !timeFilter.Before.IsZero() {
		windowed := timeFilter
		var rec *AskRecall
		if trace != nil {
			trace.Recalls = append(trace.Recalls, AskRecall{Label: "windowed", Trace: &db.RecallTrace{TopK: trace.TopK}})
			rec = &trace.Recalls[len(trace.Recalls)-1]
			windowed.Trace = rec.Trace
		}
		filtered, err := p.expandedRecall(qe, rewrites, recallQ, recallMax, windowed)
		if err == nil && len(filtered.Facts) > 0 {
			recallResult = filtered
			usedWindow = true
		}
		if rec != nil {
			rec.Facts = len(filtered.Facts)
			switch {
			case err != nil:
				rec.Error = err.Error()
				fallbackReason = "windowed error"
			case len(filtered.Facts) == 0:
				fallbackReason = "windowed returned 0"
			}
		}
		if n := exp.windowMinFacts(); n > 0 && len(recallResult.Facts) > 0 {
			normQ := normalizeForPromptMatch(question)
			kept := len(keepFacts(recallResult.Facts, func(f types.Fact) bool {
				return (filter == nil || filter(f)) && (meta.IsZero() || meta.Matches(f.Metadata)) &&
					(normQ == "" || normalizeForPromptMatch(f.Content) != normQ)
			}))
			if kept < n {
				backfillWindow = true
				var bfTrace *db.RecallTrace
				if trace != nil {
					bfTrace = &db.RecallTrace{TopK: trace.TopK}
					trace.WindowBackfill = &WindowBackfillTrace{WindowedKept: kept}
				}
				unfiltered, err := p.expandedRecall(qe, rewrites, recallQ, recallMax, db.RecallOptions{Downweight: timeFilter.Downweight, Meta: meta, Trace: bfTrace, Experiment: timeFilter.Experiment})
				if trace != nil {
					rec := AskRecall{Label: "backfill", Facts: len(unfiltered.Facts), Trace: bfTrace}
					if err != nil {
						rec.Error = err.Error()
					}
					trace.Recalls = append(trace.Recalls, rec)
				}
				if err == nil {
					recallResult.Facts = mergeWindowFirst(recallResult.Facts, unfiltered.Facts)
				}
			}
		}
	}

	// Experiment.Recency "expand" and its variants: the newest windows
	// first, each adding the facts it matched, until they fill the budget
	// (the first RecencyPartialPlaces places under "-partial"); the
	// unfiltered recall below fills what they leave. Under "-topic" the
	// windows search the question's topic.
	var expanded []types.Fact
	if len(recallResult.Facts) == 0 && expands {
		windowQ := question
		if windowTopic {
			if tq := RecentWorkTopic(question); tq != "" {
				windowQ = tq
			}
		}
		places := resolvedMaxFacts
		if partial && RecencyPartialPlaces < places {
			places = RecencyPartialPlaces
		}
		windowKeep := func(f types.Fact) bool {
			return (filter == nil || filter(f)) && (meta.IsZero() || meta.Matches(f.Metadata))
		}
		var full bool
		expanded, full = p.expandingRecall(windowQ, resolvedMaxFacts, places, now, timeFilter, windowKeep, trace)
		if partial {
			expanded = firstKept(expanded, places, windowKeep)
			full = full && places >= resolvedMaxFacts
		}
		if full {
			recallResult = types.RecallResult{Query: question, Facts: expanded}
			backfillWindow = true // cut to the budget after the caller's filter
			if trace != nil {
				trace.FallbackReason = "expanded"
			}
		}
	}

	if len(recallResult.Facts) == 0 {
		var unfilteredTrace *db.RecallTrace
		if trace != nil {
			unfilteredTrace = &db.RecallTrace{TopK: trace.TopK}
			trace.FallbackReason = fallbackReason
		}
		var err2 error
		recallResult, err2 = p.expandedRecall(qe, rewrites, recallQ, recallMax, db.RecallOptions{Downweight: timeFilter.Downweight, Meta: meta, Trace: unfilteredTrace, Experiment: timeFilter.Experiment})
		if err2 == nil && len(expanded) > 0 {
			// The windows' facts first, then the unfiltered ranking, cut
			// to the budget after the caller's filter (below).
			recallResult.Facts = mergeWindowFirst(expanded, recallResult.Facts)
			backfillWindow = true
		}
		if trace != nil {
			rec := AskRecall{Label: "unfiltered", Facts: len(recallResult.Facts), Trace: unfilteredTrace}
			if err2 != nil {
				rec.Error = err2.Error()
			}
			trace.Recalls = append(trace.Recalls, rec)
		}
		if err2 != nil {
			retrievalMs := float64(time.Since(t0).Microseconds()) / 1000.0
			return Result{QuestionType: questionType, Target: target, RetrievalMs: retrievalMs},
				fmt.Errorf("recall: %w", err2)
		}
	}
	retrievalMs := float64(time.Since(t0).Microseconds()) / 1000.0

	// keep applies the caller's filter (project scoping, private-project
	// exclusion, --mine, …) and drops facts whose content is the user's
	// question verbatim (modulo case/whitespace/trailing punctuation). When
	// the corpus already contains the prompt — common when shmem hooks
	// capture the maintainer's own messages — retrieval surfaces the prompt
	// as a top fact, and synthesis then narrates "this question was asked
	// on YYYY/MM/DD…" instead of answering. PR #156's offline-judge
	// experiment attributed 36% of shmem-on losses to this exact failure
	// mode (71/199 comparisons). Excluding those rows the win rate goes
	// from 40.5% → 46.9% — ~+6pp expected on the headline once this lands.
	normPrompt := normalizeForPromptMatch(question)
	// dropReason returns why keep rejects f, or "" when it keeps it.
	dropReason := func(f types.Fact) string {
		if filter != nil && !filter(f) {
			return "caller filter"
		}
		// Recall and the self-question author sample both apply meta
		// before their cuts; this is the exact recheck.
		if !meta.IsZero() && !meta.Matches(f.Metadata) {
			return "meta"
		}
		if normPrompt != "" && normalizeForPromptMatch(f.Content) == normPrompt {
			return "prompt echo"
		}
		return ""
	}
	keep := func(f types.Fact) bool { return dropReason(f) == "" }
	// tracedKeep is keep, recording each rejection under stage.
	tracedKeep := func(stage string) func(types.Fact) bool {
		if trace == nil {
			return keep
		}
		return func(f types.Fact) bool {
			why := dropReason(f)
			if why != "" {
				trace.Drops = append(trace.Drops, FactDrop{ID: f.ID, Stage: stage, Reason: why})
			}
			return why == ""
		}
	}
	recallResult.Facts = keepFacts(recallResult.Facts, tracedKeep("recall"))
	if backfillWindow {
		if len(recallResult.Facts) > resolvedMaxFacts {
			recallResult.Facts = recallResult.Facts[:resolvedMaxFacts]
		}
		if trace != nil && trace.WindowBackfill != nil {
			trace.WindowBackfill.Returned = len(recallResult.Facts)
		}
	}

	// Experiment.Rerank: rescore the top N before the budget cut.
	if rr != nil {
		var ms, buildMs float64
		recallResult.Facts, ms, buildMs = rr.rerankTimed(p.DB.Store, llm.EmbedderFromEnv(), question, rewrites, recallResult.Facts)
		if len(recallResult.Facts) > cutDepth {
			recallResult.Facts = recallResult.Facts[:cutDepth]
		}
		retrievalMs += ms
		if trace != nil {
			trace.RerankMs, trace.RerankStatsMs = ms, buildMs
		}
	}

	// Experiment.NearDup: near-duplicates leave the ranking before the
	// budget is filled, so the places they held go to the next facts.
	if nd := exp.nearDup(); nd != nil {
		t := time.Now()
		var gone []NearDupCollapsed
		recallResult.Facts, gone = nd.collapse(recallResult.Facts)
		retrievalMs += float64(time.Since(t).Microseconds()) / 1000.0
		if trace != nil {
			trace.NearDupCollapsed = append([]NearDupCollapsed{}, gone...)
		}
	}

	// Experiment.Locality: the top facts pass score to the facts linked to
	// them before the cut. It runs after Rerank, so the facts that pass
	// score are the reranked top, and the facts it lifts are not rescored
	// (or cut back to the rerank depth) afterwards.
	var locEntered []types.FactID
	var locPreRank map[types.FactID]int
	var plAdmitted []types.FactID
	if loc := exp.locality(); loc != nil {
		t := time.Now()
		locKeep := keep
		if usedWindow {
			locKeep = func(f types.Fact) bool {
				return keep(f) && (timeFilter.Since.IsZero() || !f.Timestamp.Before(timeFilter.Since)) &&
					(timeFilter.Before.IsZero() || f.Timestamp.Before(timeFilter.Before))
			}
		}
		var lt *LocalityTrace
		if loc.Tail == LocTailPostOwn {
			// The order post-own restores is taken here, after Rerank
			// (and its External scores, when set) and NearDup, so the
			// restored order is the reranked one.
			locPreRank = make(map[types.FactID]int, len(recallResult.Facts))
			for i, f := range recallResult.Facts {
				locPreRank[f.ID] = i
			}
		}
		recallResult.Facts, lt = loc.propagate(p.DB.Store, recallResult.Facts, resolvedMaxFacts, locKeep)
		retrievalMs += float64(time.Since(t).Microseconds()) / 1000.0
		locEntered = lt.Entered
		if trace != nil {
			trace.Locality = lt
		}
	}

	// Experiment.ParentLink: linked facts from below the cut compete for
	// the budget.
	if pl != nil {
		t := time.Now()
		var admitted []types.FactID
		recallResult.Facts, admitted = admitParentLinked(p.DB.Store, recallResult.Facts, resolvedMaxFacts, pl)
		plAdmitted = admitted
		retrievalMs += float64(time.Since(t).Microseconds()) / 1000.0
		if trace != nil {
			trace.ParentLinkAdmitted = append([]types.FactID{}, admitted...)
		}
	}

	// Experiment: the turns around the top facts, placed behind them.
	if mode, top, span := exp.neighbours(); mode != "" && len(recallResult.Facts) > 0 {
		t := time.Now()
		var added int
		recallResult.Facts, added = expandNeighbours(p.DB.Store, recallResult.Facts, mode, top, span, keep, exp.sessionTurns())
		retrievalMs += float64(time.Since(t).Microseconds()) / 1000.0
		if trace != nil {
			trace.NeighboursAdded = &added
		}
	}

	// A self-question ("what do you know about me?") shares no keywords
	// with the asker's own facts, so keyword recall surfaces little of
	// them. Sample the asker's facts by author and put them ahead of the
	// keyword-ranked set, which backfills.
	if target.AskerSample && len(asker) > 0 {
		t := time.Now()
		mine, fellBack, err := askerFacts(p.DB.Store, asker, resolvedMaxFacts, timeFilter, tracedKeep("self sample"))
		if err != nil {
			warn.Warnf("retrieval", "sampling the asker's own facts failed; answering from keyword recall alone: %v", err)
		}
		if trace != nil {
			trace.Self = &SelfTrace{SampleIDs: idsOf(mine), WindowFellBack: fellBack}
			if err != nil {
				trace.Self.Error = err.Error()
			}
		}
		recallResult.Facts = mergeAskerFirst(mine, recallResult.Facts, resolvedMaxFacts)
		retrievalMs += float64(time.Since(t).Microseconds()) / 1000.0
	}

	// Experiment.OnlyIDs: the reader sees exactly the chosen facts.
	if exp != nil && len(exp.OnlyIDs) > 0 {
		chosen, err := p.DB.Store.GetMany(exp.OnlyIDs)
		if err != nil {
			return Result{}, fmt.Errorf("experiment only_ids: %w", err)
		}
		byID := make(map[types.FactID]types.Fact, len(chosen))
		for _, f := range chosen {
			byID[f.ID] = f
		}
		recallResult.Facts = recallResult.Facts[:0:0]
		for _, id := range exp.OnlyIDs {
			if f, ok := byID[id]; ok {
				recallResult.Facts = append(recallResult.Facts, f)
			}
		}
	}

	if len(recallResult.Facts) == 0 {
		return Result{
			Answer:       "No relevant memories found.",
			RawResponse:  "No relevant memories found.",
			QuestionType: questionType,
			Target:       target,
			RetrievalMs:  retrievalMs,
		}, nil
	}

	// Cap context tokens to leave headroom under the model's hard limit.
	// Frontier models commonly cap at 200K tokens; we budget ~150K for
	// retrieved facts to leave room for the system prompt, question,
	// formatting overhead, and answer reservation. Facts arrive
	// relevance-ordered from Recall, so dropping from the tail keeps
	// the highest-signal context. Pre-v0.2.2 had no cap at all —
	// long sessions could pack 200K+ tokens and the LLM call 400'd.
	// The answer reservation was sized for a 2048-token output limit:
	// any limit above that comes out of the fact budget, since Claude
	// rejects input plus max_tokens over the context window.
	contextTokenBudget := exp.contextBudget(150000 - max(0, llm.QAMaxTokens()-2048))
	var factsDropped, factsExcerpted int
	if len(recallResult.Facts) > 0 {
		recallResult.Facts = exp.frontFirst(recallResult.Facts)
		originalCount := len(recallResult.Facts)
		beforeFit := recallResult.Facts
		recallResult.Facts, factsExcerpted = fitContextBudget(question, exp.sizeLimit().cutFacts(question, recallResult.Facts), contextTokenBudget, exp.perFactTokens(contextTokenBudget))
		factsDropped = originalCount - len(recallResult.Facts)
		if loc := exp.locality(); loc != nil && len(locEntered) > 0 && (loc.Tail == LocTailPost || loc.Tail == LocTailPostOwn) {
			// Experiment.Locality Tail: the same facts are sent, with the
			// lifted ones last. beforeFit follows so the trace below
			// still pairs each kept fact with its own original.
			attached := make(map[types.FactID]bool, len(plAdmitted))
			for _, id := range plAdmitted {
				attached[id] = true
			}
			pos := make(map[types.FactID]int, len(recallResult.Facts))
			for i, f := range recallResult.Facts {
				pos[f.ID] = i
			}
			reordered := loc.tailOrder(recallResult.Facts, locEntered, locPreRank, attached)
			bf := make([]types.Fact, 0, len(beforeFit))
			for _, f := range reordered {
				bf = append(bf, beforeFit[pos[f.ID]])
			}
			beforeFit = append(bf, beforeFit[len(recallResult.Facts):]...)
			recallResult.Facts = reordered
		}
		if trace != nil {
			trace.ContextBudget = contextTokenBudget
			trace.ContextFacts = recallResult.Facts
			// fitContextBudget keeps a prefix, so the dropped facts are the
			// tail, and an excerpted fact is a kept one whose content changed.
			for i, f := range recallResult.Facts {
				if f.Content != beforeFit[i].Content {
					trace.ContextExcerpted = append(trace.ContextExcerpted, f.ID)
				}
			}
			for _, f := range beforeFit[len(recallResult.Facts):] {
				trace.ContextDropped = append(trace.ContextDropped, f.ID)
			}
		}
		// The answer carries a note about the trim (Result.TrimNote); this
		// warning adds advice for whoever reads the process's stderr.
		if factsDropped > 0 && !skipTrimWarning {
			warn.Warnf("retrieval",
				"trimmed %d of %d facts to fit the %d-token context budget — narrow the question (or lower --max-facts) if the missing facts mattered",
				factsDropped, originalCount, contextTokenBudget)
		}
		if factsExcerpted > 0 && !skipTrimWarning {
			warn.Warnf("retrieval",
				"%d large fact(s) reduced to their question-relevant excerpts to fit the context budget",
				factsExcerpted)
		}
	}

	// Format context, labeling the records so the answer can cite them.
	// A teammate's capture provenance never reaches the model.
	own := newOwnership(asker, trustOwner)
	recallResult.Facts = fenceForeign(recallResult.Facts, own, foreignMetadata)
	shown := recallResult.Facts
	rd := exp.readerDedup()
	if rd != nil {
		var gone []NearDupCollapsed
		shown, gone = rd.collapse(shown)
		recallResult.Facts = originalRecords(shown, recallResult.Facts)
		if trace != nil {
			trace.ReaderDedupCollapsed = append([]NearDupCollapsed{}, gone...)
		}
	}
	context, records := formatContext(shown, 0, asker, names, own, true)
	if rd != nil {
		records = originalRecords(records, recallResult.Facts)
	}
	today := now.Format("2006/01/02")

	// Build prompt and generate. Chat path uses concise=false to preserve
	// verbose, human-readable answers; benchmark callers pass concise=true.
	prompt := exp.stripAntiRefusal(BuildCitedPrompt(question, context, target.PromptType, today, exp.concisePrompt()))
	if exp != nil && exp.PromptWriter == PromptWriterReader {
		if w, werr := llm.CompleteOrGenerate(p.LLM, instructionWriterPrompt(question, today)); werr == nil {
			if ins := strings.TrimSpace(w.Text); ins != "" {
				if len(ins) > maxWrittenInstructions {
					ins = ins[:maxWrittenInstructions]
				}
				prompt = buildWrittenPrompt(question, context, ins, today)
			}
		}
	}

	t1 := time.Now()
	completion, err := llm.CompleteOrGenerate(p.LLM, prompt)
	if err == nil && exp.readerVerify() {
		completion = p.verifyDraft(completion, question, context, today, exp)
	}
	rawResponse := completion.Text
	synthesisMs := float64(time.Since(t1).Microseconds()) / 1000.0

	factIDs := make([]string, 0, len(recallResult.Facts))
	for _, f := range recallResult.Facts {
		factIDs = append(factIDs, string(f.ID))
	}
	if trace != nil {
		trace.FactIDs = append(trace.FactIDs, factIDs...)
	}

	if err != nil {
		return Result{
			QuestionType:   questionType,
			Target:         target,
			FactsConsulted: len(recallResult.Facts),
			FactIDs:        factIDs,
			RetrievalMs:    retrievalMs,
			SynthesisMs:    synthesisMs,
			FactsDropped:   factsDropped,
			FactsExcerpted: factsExcerpted,
		}, fmt.Errorf("synthesis: %w", err)
	}

	// Renumber the citation markers 1..n by first appearance, dropping
	// any that name no record, then extract the answer from the result
	// under the target's rule.
	marked, cited := resolveCitations(rawResponse, records)
	rawResponse = RenderCitations(marked)
	answer := target.extractAnswer(rawResponse)
	if note := completion.TruncationNote(); note != "" {
		answer += note
		rawResponse += note
		marked += note
	}

	result := Result{
		Answer:         answer,
		RawResponse:    rawResponse,
		MarkedResponse: marked,
		Truncated:      completion.Truncated,
		QuestionType:   questionType,
		Target:         target,
		FactsConsulted: len(recallResult.Facts),
		FactIDs:        factIDs,
		Citations:      buildCitations(cited, own, names),
		RetrievalMs:    retrievalMs,
		SynthesisMs:    synthesisMs,
		FactsDropped:   factsDropped,
		FactsExcerpted: factsExcerpted,
	}
	if note := result.TrimNote(); note != "" {
		result.Answer += note
		result.RawResponse += note
		result.MarkedResponse += note
	}
	return result, nil
}

// fitContextBudget keeps facts, in order, until their estimated tokens
// fill budget, and returns them with the number it cut to excerpts.
// Facts arrive relevance-ordered from Recall, so dropping from the tail
// keeps the highest-signal context. No single fact may consume more than
// maxPerFact tokens (half the budget in production): one oversized fact
// can't starve the rest, and a top-ranked oversized fact can't blow the
// model's hard context limit.
// Oversized facts are reduced to their question-relevant slice
// (SelectRelevantSlice) rather than dropped whole or passed through whole;
// the first fact gets no exemption, or a single 225K-token fact would make
// a 225K-token prompt and a deterministic 400.
func fitContextBudget(question string, facts []types.Fact, budget, maxPerFact int) (kept []types.Fact, excerpted int) {
	maxPerFactTokens := maxPerFact
	budgetUsed := 0
	kept = facts[:0:0]
	for _, f := range facts {
		remaining := budget - budgetUsed
		if remaining <= 0 {
			break
		}
		perFactCap := min(remaining, maxPerFactTokens)
		cost := types.EstimateTokens(f.Content)
		if cost > perFactCap {
			f.Content = SelectRelevantSlice(question, f.Content, perFactCap)
			cost = types.EstimateTokens(f.Content)
			excerpted++
		}
		kept = append(kept, f)
		budgetUsed += cost
	}
	return kept, excerpted
}

// expandingRecall is Experiment.Recency "expand": one recall per window
// of RecencyWindows ending at now, newest first, each limited to
// [now - window, now], each asking for maxFacts facts. Each window adds, in
// its own rank order, the facts the narrower windows did not return. It
// stops after the first window whose running total holds places facts that
// keep accepts, and reports whether one did (full); otherwise the caller
// backfills from the unfiltered recall. The window recalls take the caller's Downweight, Meta
// and recall experiment, without the full-scan floor and the recency
// candidates, so each counts only facts an index matched (or temporal
// expansion added), not the floor's padding or the newest facts as such.
// A window recall that errors adds nothing.
func (p *Pipeline) expandingRecall(question string, maxFacts, places int, now time.Time, base db.RecallOptions, keep func(types.Fact) bool, trace *AskTrace) (facts []types.Fact, full bool) {
	rx := db.RecallExperiment{}
	if base.Experiment != nil {
		rx = *base.Experiment
	}
	rx.NoFloorPad, rx.NoRecency = true, true
	seen := map[types.FactID]bool{}
	kept := 0
	for _, w := range RecencyWindows {
		opts := db.RecallOptions{Since: now.Add(-w), Downweight: base.Downweight, Meta: base.Meta, Experiment: &rx}
		var rec *AskRecall
		if trace != nil {
			trace.Recalls = append(trace.Recalls, AskRecall{Label: "expand " + w.String(), Trace: &db.RecallTrace{TopK: trace.TopK}})
			rec = &trace.Recalls[len(trace.Recalls)-1]
			opts.Trace = rec.Trace
		}
		res, err := p.DB.Recall(question, maxFacts, 0, opts)
		if rec != nil {
			rec.Facts = len(res.Facts)
			if err != nil {
				rec.Error = err.Error()
			}
		}
		if err != nil {
			continue
		}
		for _, f := range res.Facts {
			if seen[f.ID] {
				continue
			}
			seen[f.ID] = true
			facts = append(facts, f)
			if keep(f) {
				kept++
			}
		}
		if kept >= places {
			return facts, true
		}
	}
	return facts, false
}

// firstKept returns the shortest prefix of facts that holds n facts keep
// accepts (all of facts when it holds fewer).
func firstKept(facts []types.Fact, n int, keep func(types.Fact) bool) []types.Fact {
	kept := 0
	for i, f := range facts {
		if keep(f) {
			kept++
			if kept == n {
				return facts[:i+1]
			}
		}
	}
	return facts
}

// keepFacts returns the facts for which keep is true, in order.
func keepFacts(facts []types.Fact, keep func(types.Fact) bool) []types.Fact {
	kept := facts[:0:0]
	for _, f := range facts {
		if keep(f) {
			kept = append(kept, f)
		}
	}
	return kept
}

// askerOversample is how many candidates askerFacts draws per slot, so
// the caller's filter can reject most of them (a project-scoped ask over a
// store where the asker's facts span many projects) and the sample still
// fills.
const askerOversample = 4

// askerFacts samples up to n of the asker's own facts for a self-question,
// newest first.
//
// It takes user and assistant statements only: in a hook-captured store
// most facts are tool output, which says little about who the asker is
// and can be very large. Candidates are spread across the asker's whole
// history rather than taken newest first, since the newest N describe the
// last hour, not the person. The question's time window, the caller's
// filter (keep), and the read-time down-weighting all apply, as they do to
// keyword recall.
//
// fellBack reports that the window held none of the asker's facts and the
// sample was drawn without it.
func askerFacts(s *store.FactStore, asker []string, n int, opts db.RecallOptions, keep func(types.Fact) bool) (facts []types.Fact, fellBack bool, err error) {
	q := store.AuthorSample{
		Users:   asker,
		Sources: []types.Source{types.SourceUser, types.SourceLLM},
		Since:   opts.Since,
		Before:  opts.Before,
		N:       n * askerOversample,
		Meta:    opts.Meta,
	}
	candidates, err := s.SampleByAuthor(q)
	if err == nil && len(candidates) == 0 && (!q.Since.IsZero() || !q.Before.IsZero()) {
		// As in Ask's recall: an empty window means the time reference
		// was likely narrative, not a wallclock filter.
		q.Since, q.Before = time.Time{}, time.Time{}
		candidates, err = s.SampleByAuthor(q)
		fellBack = true
	}
	if err != nil {
		return nil, fellBack, err
	}
	candidates = keepFacts(candidates, func(f types.Fact) bool {
		// Down-weighting demotes self-answer echoes and harness
		// boilerplate in ranking; with no ranking here, drop them.
		if opts.Downweight != nil && opts.Downweight(f) < 1 {
			return false
		}
		return keep(f)
	})
	return spread(candidates, n), fellBack, nil
}

// spread returns n facts from facts spaced evenly through it, preserving
// order, or all of facts when there are no more than n.
func spread(facts []types.Fact, n int) []types.Fact {
	if len(facts) <= n {
		return facts
	}
	out := make([]types.Fact, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, facts[i*len(facts)/n])
	}
	return out
}

// mergeAskerFirst puts the asker's own facts ahead of the keyword-ranked
// set, deduplicated by ID and capped at maxFacts.
func mergeAskerFirst(mine, ranked []types.Fact, maxFacts int) []types.Fact {
	seen := make(map[types.FactID]bool, len(mine)+len(ranked))
	out := make([]types.Fact, 0, min(maxFacts, len(mine)+len(ranked)))
	for _, fs := range [][]types.Fact{mine, ranked} {
		for _, f := range fs {
			if len(out) >= maxFacts {
				return out
			}
			if !seen[f.ID] {
				seen[f.ID] = true
				out = append(out, f)
			}
		}
	}
	return out
}
