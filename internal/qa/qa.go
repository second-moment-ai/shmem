package qa

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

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
	// Classifier names what chose QuestionType: "regex" (the default),
	// "llm" (SHMEM_QA_CLASSIFIER=llm), or "llm-fallback-regex".
	Classifier     string
	FactsConsulted int
	// FactIDs lists the IDs of the facts that were actually fed to the
	// LLM (post-filter, post-context-budget trim). Populated so callers
	// can log per-fact retrieval telemetry without having to re-run the
	// recall. Order matches the order facts were inserted into the
	// prompt (relevance-ordered from Recall).
	FactIDs     []string
	RetrievalMs float64
	SynthesisMs float64
	// MaxFacts is the retrieval budget Ask resolved (operator override,
	// explicit caller value, or the per-type budget).
	MaxFacts int
	// Prompt is the exact prompt sent to the LLM; empty when Ask returned
	// before synthesis. Exposed so benchmark traces can record what the
	// production path actually sent.
	Prompt string
	// TimeFiltered reports that the facts came from the time-filtered
	// recall (the question carried a time phrase and the window was not
	// empty) rather than the plain recall.
	TimeFiltered bool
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
// Examples: "in the last hour" → since=now-1h, "yesterday" → since=yesterday 00:00, before=today 00:00
var relTimePatterns = []struct {
	re       *regexp.Regexp
	duration func([]string) (since, before time.Duration) // relative to now
}{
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
	{regexp.MustCompile(`(?i)\btoday\b`), func(_ []string) (time.Duration, time.Duration) {
		return 24 * time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\byesterday\b`), func(_ []string) (time.Duration, time.Duration) {
		return 48 * time.Hour, 24 * time.Hour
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
	{regexp.MustCompile(`(?i)\b(?:recently|just now|just)\b`), func(_ []string) (time.Duration, time.Duration) {
		return time.Hour, 0
	}},
	{regexp.MustCompile(`(?i)\b(\d+)\s*minutes? ago\b`), func(m []string) (time.Duration, time.Duration) {
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n+5) * time.Minute, time.Duration(max(n-5, 0)) * time.Minute
	}},
}

func extractTimeFilter(question string, now time.Time) db.RecallOptions {
	for _, p := range relTimePatterns {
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

	// NoTimeFilter skips the time-filtered recall Ask otherwise tries
	// first when the question carries a time phrase ("last week", "in
	// May"), so recall is the plain keyword-ranked set for every question.
	// A measurement seam for the benchmark's ask arm; the chat path never
	// sets it.
	NoTimeFilter bool

	// ConcisePrompt builds the prompt with concise=true, the form the
	// benchmark's hand-assembled arms use, instead of the chat path's
	// concise=false. A measurement seam for the benchmark's ask arm; the
	// chat path never sets it.
	ConcisePrompt bool

	// Asker lists the identities that mean "the person asking": the author
	// stamp and, once learned, the account. It lets the synthesis model
	// tell the asker's memories from a teammate's — see FormatContextFor.
	// The last non-empty entry is the name the asker is shown under, so
	// callers list the account after the stamp.
	Asker []string
}

// Ask answers a question grounded in memory.
//
// Pipeline:
//  1. Classify question type (regex, no LLM; SHMEM_QA_CLASSIFIER=llm
//     asks the LLM instead, for comparison)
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
	noTimeFilter := false
	concisePrompt := false
	var asker []string
	if len(opts) > 0 {
		if !opts[0].Now.IsZero() {
			now = opts[0].Now
		}
		explicitMaxFacts = opts[0].MaxFactsExplicit
		noTimeFilter = opts[0].NoTimeFilter
		concisePrompt = opts[0].ConcisePrompt
		asker = opts[0].Asker
	}

	questionType, classifier := p.classify(question)

	// Retrieval budget: an operator override, an explicitly-supplied
	// caller value, or the question's answer shape. Local and
	// deterministic.
	resolvedMaxFacts := p.routeMaxFacts(questionType, maxFacts, explicitMaxFacts)
	if os.Getenv(envVerbose) != "" {
		fmt.Fprintf(os.Stderr, "shmem: qa routing: type=%s → max_facts=%d\n", questionType, resolvedMaxFacts)
	}

	// Extract time filters from question and try filtered recall first.
	// If the time window returns no results, fall back to unfiltered recall
	// (the time reference was likely narrative, not a wallclock filter).
	timeFilter := extractTimeFilter(question, now)
	if noTimeFilter {
		timeFilter.Since, timeFilter.Before = time.Time{}, time.Time{}
	}

	// Read-time query-aware relevance: demote low-signal facts (captured tool
	// outputs, past-answer echoes, harness boilerplate) for this question type
	// so substantive facts rank into the top-N. nil when the kill switch is
	// set; benchmark callers (direct Recall, no option) are unaffected.
	timeFilter.Downweight = buildDownweight(questionType)

	t0 := time.Now()
	var recallResult types.RecallResult
	timeFiltered := false

	if !timeFilter.Since.IsZero() || !timeFilter.Before.IsZero() {
		filtered, err := p.DB.Recall(question, resolvedMaxFacts, 0, timeFilter)
		if err == nil && len(filtered.Facts) > 0 {
			recallResult = filtered
			timeFiltered = true
		}
	}

	if len(recallResult.Facts) == 0 {
		var err2 error
		recallResult, err2 = p.DB.Recall(question, resolvedMaxFacts, 0, db.RecallOptions{Downweight: timeFilter.Downweight})
		if err2 != nil {
			retrievalMs := float64(time.Since(t0).Microseconds()) / 1000.0
			return Result{QuestionType: questionType, Classifier: classifier, RetrievalMs: retrievalMs, MaxFacts: resolvedMaxFacts},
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
	keep := func(f types.Fact) bool {
		if filter != nil && !filter(f) {
			return false
		}
		return normPrompt == "" || normalizeForPromptMatch(f.Content) != normPrompt
	}
	recallResult.Facts = keepFacts(recallResult.Facts, keep)

	// A self-question ("what do you know about me?") shares no keywords
	// with the asker's own facts, so keyword recall surfaces little of
	// them. Sample the asker's facts by author and put them ahead of the
	// keyword-ranked set, which backfills.
	if questionType == QuestionSelf && len(asker) > 0 {
		t := time.Now()
		mine, err := askerFacts(p.DB.Store, asker, resolvedMaxFacts, timeFilter, keep)
		if err != nil {
			warn.Warnf("retrieval", "sampling the asker's own facts failed; answering from keyword recall alone: %v", err)
		}
		recallResult.Facts = mergeAskerFirst(mine, recallResult.Facts, resolvedMaxFacts)
		retrievalMs += float64(time.Since(t).Microseconds()) / 1000.0
	}

	if len(recallResult.Facts) == 0 {
		return Result{
			Answer:       "No relevant memories found.",
			RawResponse:  "No relevant memories found.",
			QuestionType: questionType,
			Classifier:   classifier,
			RetrievalMs:  retrievalMs,
			MaxFacts:     resolvedMaxFacts,
		}, nil
	}

	// Cap context tokens to leave headroom under the model's hard limit.
	// Frontier models commonly cap at 200K tokens; we budget ~150K for
	// retrieved facts to leave room for the system prompt, question,
	// formatting overhead, and answer reservation. Facts arrive
	// relevance-ordered from Recall, so dropping from the tail keeps
	// the highest-signal context. Pre-v0.2.2 had no cap at all —
	// long sessions could pack 200K+ tokens and the LLM call 400'd.
	const contextTokenBudget = 150000
	// No single fact may consume more than half the budget: one oversized
	// fact can't starve the rest, and — critically — a top-ranked oversized
	// fact can no longer blow the model's hard context limit. Oversized facts
	// are reduced to their question-relevant slice (SelectRelevantSlice: split
	// into sub-facts, match, keep the relevant chunks) rather than dropped
	// whole or, worse, passed through whole. Pre-fix, the first fact bypassed
	// the budget check entirely (`&& len(kept) > 0`), so a single 225K-token
	// fact produced a 225K-token prompt and a deterministic 400.
	const maxPerFactTokens = contextTokenBudget / 2
	if len(recallResult.Facts) > 0 {
		originalCount := len(recallResult.Facts)
		budgetUsed := 0
		slicedCount := 0
		kept := recallResult.Facts[:0:0]
		for _, f := range recallResult.Facts {
			remaining := contextTokenBudget - budgetUsed
			if remaining <= 0 {
				break
			}
			perFactCap := remaining
			if perFactCap > maxPerFactTokens {
				perFactCap = maxPerFactTokens
			}
			cost := types.EstimateTokens(f.Content)
			if cost > perFactCap {
				// Reduce this fact to its question-relevant slice that fits.
				f.Content = SelectRelevantSlice(question, f.Content, perFactCap)
				cost = types.EstimateTokens(f.Content)
				slicedCount++
			}
			kept = append(kept, f)
			budgetUsed += cost
		}
		recallResult.Facts = kept
		if dropped := originalCount - len(kept); dropped > 0 {
			// Loud-on-trim: surface dropped tail facts so the user can tighten
			// the query, narrow the project, or raise the budget.
			warn.Warnf("retrieval",
				"trimmed %d of %d facts to fit the %d-token context budget — narrow the question (or lower --max-facts) if the missing facts mattered",
				dropped, originalCount, contextTokenBudget)
		}
		if slicedCount > 0 {
			warn.Warnf("retrieval",
				"%d large fact(s) reduced to their question-relevant excerpts to fit the context budget",
				slicedCount)
		}
	}

	// Format context
	context := FormatContextFor(recallResult.Facts, 0, asker)
	today := now.Format("2006/01/02")

	// Build prompt and generate. Chat path uses concise=false to preserve
	// verbose, human-readable answers; benchmark callers pass concise=true,
	// and the benchmark's ask arm can ask for it through ConcisePrompt.
	prompt := BuildPrompt(question, context, questionType, today, concisePrompt)

	t1 := time.Now()
	rawResponse, err := p.LLM.Generate(prompt)
	synthesisMs := float64(time.Since(t1).Microseconds()) / 1000.0

	factIDs := make([]string, 0, len(recallResult.Facts))
	for _, f := range recallResult.Facts {
		factIDs = append(factIDs, string(f.ID))
	}

	if err != nil {
		return Result{
			QuestionType:   questionType,
			Classifier:     classifier,
			FactsConsulted: len(recallResult.Facts),
			FactIDs:        factIDs,
			RetrievalMs:    retrievalMs,
			SynthesisMs:    synthesisMs,
			MaxFacts:       resolvedMaxFacts,
			Prompt:         prompt,
			TimeFiltered:   timeFiltered,
		}, fmt.Errorf("synthesis: %w", err)
	}

	// Extract answer
	answer := ExtractAnswer(rawResponse, questionType)

	return Result{
		Answer:         answer,
		RawResponse:    rawResponse,
		QuestionType:   questionType,
		Classifier:     classifier,
		FactsConsulted: len(recallResult.Facts),
		FactIDs:        factIDs,
		RetrievalMs:    retrievalMs,
		SynthesisMs:    synthesisMs,
		MaxFacts:       resolvedMaxFacts,
		Prompt:         prompt,
		TimeFiltered:   timeFiltered,
	}, nil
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
func askerFacts(s *store.FactStore, asker []string, n int, opts db.RecallOptions, keep func(types.Fact) bool) ([]types.Fact, error) {
	q := store.AuthorSample{
		Users:   asker,
		Sources: []types.Source{types.SourceUser, types.SourceLLM},
		Since:   opts.Since,
		Before:  opts.Before,
		N:       n * askerOversample,
	}
	candidates, err := s.SampleByAuthor(q)
	if err == nil && len(candidates) == 0 && (!q.Since.IsZero() || !q.Before.IsZero()) {
		// As in Ask's recall: an empty window means the time reference
		// was likely narrative, not a wallclock filter.
		q.Since, q.Before = time.Time{}, time.Time{}
		candidates, err = s.SampleByAuthor(q)
	}
	if err != nil {
		return nil, err
	}
	candidates = keepFacts(candidates, func(f types.Fact) bool {
		// Down-weighting demotes self-answer echoes and harness
		// boilerplate in ranking; with no ranking here, drop them.
		if opts.Downweight != nil && opts.Downweight(f) < 1 {
			return false
		}
		return keep(f)
	})
	return spread(candidates, n), nil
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
