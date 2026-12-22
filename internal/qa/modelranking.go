package qa

import (
	"context"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// The model ranking stages: query expansion and a Claude Haiku 5.5
// reranker, each a model call per ask, so each costs money and adds
// latency. They are off by default and need nothing until turned on:
// ModelRankingEnv=on turns both on. In the retrieval study, measured with
// the model-free stages on, the reranker added 3.8 points of
// essential-fact recall [+2.9, +4.8] at about $0.0086 and 8.6 s (median,
// measured in batch) per question, and query expansion 1.7 points at
// about $0.00007 and 1.2 s. A call that fails or runs past the timeout
// leaves Ask as it would be with the stage off.
const (
	// ModelRankingEnv: on, or off (the default).
	ModelRankingEnv = "SHMEM_QA_MODEL_RANKING"
	// ModelRerankEnv: n:chars:chunk:lift (ParseModelRerank), or off.
	// Read only when ModelRankingEnv is on.
	ModelRerankEnv = "SHMEM_QA_MODEL_RERANK"
	// QueryExpansionEnv: weight[:max] (ParseQueryExpansion), or off.
	// Read only when ModelRankingEnv is on.
	QueryExpansionEnv = "SHMEM_QA_QUERY_EXPANSION"
	// ModelRankingTimeoutEnv: a Go duration, how long Ask waits for both
	// stages' model calls together before going on without them.
	ModelRankingTimeoutEnv = "SHMEM_QA_MODEL_RANKING_TIMEOUT"
	// ModelRankingKeyEnv: the Anthropic API key the stages use. Unset,
	// they use SHMEM_ANTHROPIC_KEY, then ANTHROPIC_API_KEY.
	ModelRankingKeyEnv = "SHMEM_QA_MODEL_RANKING_KEY"
)

// ModelRankingModel is the model both stages call.
const ModelRankingModel = "claude-haiku-5-5"

// Defaults, at the values the study measured.
var (
	defaultModelRerank         = ModelRerank{N: 300, Chars: 500, Chunk: 100, Lift: 100}
	defaultQueryExpansion      = QueryExpansion{Weight: 0.25}
	defaultModelRankingTimeout = 15 * time.Second
)

// modelCall sends one prompt to the ranking model and returns its text.
type modelCall func(ctx context.Context, prompt string) (string, error)

// ModelRanking is the set of model ranking stages Ask applies; nil (from
// modelRankingFromEnv) is all of them off.
type ModelRanking struct {
	Rerank    *ModelRerank
	Expansion *QueryExpansion
	// Timeout bounds the two stages' model calls together: the rerank
	// gets what the rewrites left, and a stage that runs past it is left
	// out. Recall between them is not counted. Kept well under a remote
	// client's 30 s request timeout so the answer still fits.
	Timeout time.Duration
	call    modelCall
}

// modelRankingFromEnv reads the model ranking stages from the
// environment: nil unless ModelRankingEnv is on. An invalid sub-setting
// warns and keeps its default; with no API key the stages are off, with
// a warning.
func modelRankingFromEnv() *ModelRanking {
	if !onOffFromEnv(ModelRankingEnv, false) {
		return nil
	}
	m := &ModelRanking{Timeout: defaultModelRankingTimeout}
	rr, err := ParseModelRerank(os.Getenv(ModelRerankEnv))
	if err != nil {
		d := defaultModelRerank
		warn.Warnf("config", "%s is invalid (%v); using the default %s", ModelRerankEnv, err, &d)
		rr = &d
	}
	m.Rerank = rr
	qe, err := ParseQueryExpansion(os.Getenv(QueryExpansionEnv))
	if err != nil {
		d := defaultQueryExpansion
		warn.Warnf("config", "%s is invalid (%v); using the default %s", QueryExpansionEnv, err, &d)
		qe = &d
	}
	m.Expansion = qe
	if v := strings.TrimSpace(os.Getenv(ModelRankingTimeoutEnv)); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			m.Timeout = d
		} else {
			warn.Warnf("config", "%s=%q is not a positive duration; using %s", ModelRankingTimeoutEnv, v, defaultModelRankingTimeout)
		}
	}
	if m.Rerank == nil && m.Expansion == nil {
		return nil
	}
	key := firstNonEmptyEnv(ModelRankingKeyEnv, "SHMEM_ANTHROPIC_KEY", "ANTHROPIC_API_KEY")
	if key == "" {
		warn.Warnf("config", "%s=on needs an Anthropic API key (%s, SHMEM_ANTHROPIC_KEY or ANTHROPIC_API_KEY); answering without model ranking", ModelRankingEnv, ModelRankingKeyEnv)
		return nil
	}
	m.call = newModelCall(key)
	return m
}

// firstNonEmptyEnv returns the first of the named variables that is set.
func firstNonEmptyEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// newModelCall builds the stages' model call from an API key; tests
// replace it.
var newModelCall = anthropicModelCall

// anthropicModelCall calls ModelRankingModel on the Anthropic API at low
// effort, with no retries: the caller's timeout bounds the call, and a
// failed call only leaves its stage out.
func anthropicModelCall(key string) modelCall {
	opts := append(llm.AnthropicClientOptions(key), option.WithMaxRetries(0))
	client := anthropic.NewClient(opts...)
	return func(ctx context.Context, prompt string) (string, error) {
		msg, err := client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:        anthropic.Model(ModelRankingModel),
			MaxTokens:    4000,
			OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortLow},
			Messages: []anthropic.MessageParam{
				anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
			},
		})
		if err != nil {
			return "", err
		}
		if os.Getenv(envVerbose) != "" {
			fmt.Fprintf(os.Stderr, "shmem: model ranking call: in=%d out=%d tokens stop=%s\n", msg.Usage.InputTokens, msg.Usage.OutputTokens, msg.StopReason)
		}
		// A reply cut short (max_tokens) would leave the records it never
		// reached ungraded; fail the call so the stage is left out whole.
		if msg.StopReason != anthropic.StopReasonEndTurn {
			return "", fmt.Errorf("model ranking reply stopped early: %s", msg.StopReason)
		}
		return llm.FirstTextBlock(msg.Content), nil
	}
}

// String gives the settings for SHMEM_VERBOSE.
func (m *ModelRanking) String() string {
	if m == nil {
		return "model_ranking=off"
	}
	return fmt.Sprintf("model_ranking=on model_rerank=%s query_expansion=%s model_timeout=%s", m.Rerank, m.Expansion, m.Timeout)
}

// ModelRerank has the ranking model grade the top N facts 0 to 3 for the
// question, after the light reranker, and lifts each fact Lift places in
// that order per grade point. The facts go in chunks of Chunk, sent in
// parallel, each fact as its first Chars characters. If any chunk fails
// or runs past the timeout, the order stays the light reranker's.
type ModelRerank struct {
	N     int     `json:"n"`
	Chars int     `json:"chars"`
	Chunk int     `json:"chunk"`
	Lift  float64 `json:"lift"`
}

// ParseModelRerank reads "n:chars:chunk:lift", for example
// "300:500:100:100" (the default). "off" is nil; an empty string is the
// default.
func ParseModelRerank(v string) (*ModelRerank, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		d := defaultModelRerank
		return &d, nil
	}
	if strings.EqualFold(v, settingOff) {
		return nil, nil
	}
	f, err := parseFields(v, 4)
	if err != nil {
		return nil, fmt.Errorf("model rerank %q: %v (n:chars:chunk:lift)", v, err)
	}
	for i, name := range []string{"n", "chars", "chunk"} {
		if f[i] != math.Trunc(f[i]) || f[i] < 1 {
			return nil, fmt.Errorf("model rerank %q: %s must be a positive integer", v, name)
		}
	}
	if f[0] < 2 || f[0] > 1000 {
		return nil, fmt.Errorf("model rerank %q: n must be in [2, 1000]", v)
	}
	if f[1] > 4000 {
		return nil, fmt.Errorf("model rerank %q: chars must be at most 4000", v)
	}
	if f[2] > 200 {
		return nil, fmt.Errorf("model rerank %q: chunk must be at most 200", v)
	}
	return &ModelRerank{N: int(f[0]), Chars: int(f[1]), Chunk: int(f[2]), Lift: f[3]}, nil
}

// String gives the setting in ParseModelRerank's syntax, "off" for nil.
func (r *ModelRerank) String() string {
	if r == nil {
		return settingOff
	}
	return fmt.Sprintf("%d:%d:%d:%g", r.N, r.Chars, r.Chunk, r.Lift)
}

// depth is the recall depth under the setting: at least N.
func (r *ModelRerank) depth(d int) int {
	if r == nil {
		return d
	}
	return max(d, r.N)
}

// modelRerankPrompt is the grading prompt of the study.
const modelRerankPrompt = `You grade search results from a memory store for one question. The store holds short records from past work sessions: messages, notes, decisions, and tool output.

Question: %s

Below are %d records, each shown as its first %d characters after a number in brackets. Grade every record for how much it helps answer the question:
3 = states information the answer needs
2 = closely related; likely useful context
1 = same topic, little use
0 = unrelated

Reply with one line per record graded 1 or more, as "number grade" (for example "17 3"). Leave out records graded 0. No other text.

%s`

// gradeLine matches one "number grade" line of a grading reply; text
// after the grade ("17 3.", "17 3 (states the fix)") is ignored, so a
// model's stray note does not drop the grade.
var gradeLine = regexp.MustCompile(`(?m)^\s*\[?(\d+)\]?\s*[:\-]?\s*([0-3])\b.*$`)

// parseGrades reads a grading reply for n records: position (1-based) to
// grade, grades of 1 or more only.
func parseGrades(reply string, n int) map[int]int {
	out := map[int]int{}
	for _, m := range gradeLine.FindAllStringSubmatch(reply, -1) {
		j, _ := strconv.Atoi(m[1])
		g, _ := strconv.Atoi(m[2])
		if j >= 1 && j <= n && g > 0 {
			out[j] = g
		}
	}
	return out
}

// head gives s's first n characters with whitespace runs folded to one
// space.
func head(s string, n int) string {
	if utf8.RuneCountInString(s) > n {
		i, c := 0, 0
		for i = range s {
			if c == n {
				break
			}
			c++
		}
		s = s[:i]
	}
	return strings.Join(strings.Fields(s), " ")
}

// apply grades the top N matched facts and returns the new order, or
// facts unchanged (with the error) when any call fails or times out.
func (r *ModelRerank) apply(ctx context.Context, call modelCall, question string, facts []types.Fact, unmatched map[types.FactID]bool) ([]types.Fact, error) {
	if r == nil || call == nil || len(facts) < 2 {
		return facts, nil
	}
	var places []int
	for i := 0; i < min(r.N, len(facts)); i++ {
		if !unmatched[facts[i].ID] {
			places = append(places, i)
		}
	}
	n := len(places)
	if n < 2 {
		return facts, nil
	}
	grades := make([]int, n)
	// The first failed chunk cancels the rest: their grades would be
	// discarded anyway.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for start := 0; start < n; start += r.Chunk {
		end := min(start+r.Chunk, n)
		var items strings.Builder
		for j := start; j < end; j++ {
			fmt.Fprintf(&items, "[%d] %s\n", j-start+1, head(facts[places[j]].Content, r.Chars))
		}
		prompt := fmt.Sprintf(modelRerankPrompt, question, end-start, r.Chars, strings.TrimSuffix(items.String(), "\n"))
		wg.Add(1)
		go func(start, end int, prompt string) {
			defer wg.Done()
			reply, err := call(ctx, prompt)
			// An empty reply grades every record 0 (the prompt leaves
			// zeros out), but text with no grade line is unreadable:
			// grading it 0 would sink its chunk under the others.
			if err == nil && strings.TrimSpace(reply) != "" && !gradeLine.MatchString(reply) {
				err = fmt.Errorf("model rerank reply has no grade lines")
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				return
			}
			for j, g := range parseGrades(reply, end-start) {
				grades[start+j-1] = g
			}
		}(start, end, prompt)
	}
	wg.Wait()
	if firstErr != nil {
		return facts, firstErr
	}
	// Each fact scores its place from the bottom plus Lift per grade
	// point; ties keep the current order.
	order := make([]int, n)
	score := make([]float64, n)
	for j := range order {
		order[j] = j
		score[j] = float64(n-j) + r.Lift*float64(grades[j])
	}
	sort.SliceStable(order, func(a, b int) bool { return score[order[a]] > score[order[b]] })
	out := append([]types.Fact(nil), facts...)
	for j, k := range order {
		out[places[j]] = facts[places[k]]
	}
	return out, nil
}

// QueryExpansion has the ranking model rewrite the question into a few
// short search queries before recall. Recall runs once for the question
// and once for each rewrite, and the rankings are fused by weighted
// reciprocal rank: a fact scores 1/(60+rank) from the question's ranking
// plus Weight/(60+rank) from each rewrite's.
type QueryExpansion struct {
	// Weight is each rewrite ranking's fusion weight; the question's own
	// ranking weighs 1.
	Weight float64 `json:"weight"`
	// Max is the most rewrites used; 0 uses all the model wrote (at most
	// maxRewrites).
	Max int `json:"max,omitempty"`
}

const (
	expansionK  = 60
	maxRewrites = 5
)

// ParseQueryExpansion reads "weight[:max]", for example "0.25" (the
// default) or "0.3:3". "off" is nil; an empty string is the default.
func ParseQueryExpansion(v string) (*QueryExpansion, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		d := defaultQueryExpansion
		return &d, nil
	}
	if strings.EqualFold(v, settingOff) {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("query expansion %q: want weight[:max]", v)
	}
	w, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil || w <= 0 || w > 10 {
		return nil, fmt.Errorf("query expansion %q: weight must be in (0, 10]", v)
	}
	qe := &QueryExpansion{Weight: w}
	if len(parts) == 2 {
		n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || n < 0 || n > maxRewrites {
			return nil, fmt.Errorf("query expansion %q: max must be in [0, %d]", v, maxRewrites)
		}
		qe.Max = n
	}
	return qe, nil
}

// String gives the setting in ParseQueryExpansion's syntax, "off" for nil.
func (qe *QueryExpansion) String() string {
	if qe == nil {
		return settingOff
	}
	if qe.Max > 0 {
		return fmt.Sprintf("%g:%d", qe.Weight, qe.Max)
	}
	return fmt.Sprintf("%g", qe.Weight)
}

// queryRewritePrompt asks for short search queries that would find the
// memories answering a question.
const queryRewritePrompt = `You turn a question into search queries for a memory store. The store holds short records from past work sessions: messages people wrote, notes, decisions, and output from tools and commands (file paths, identifiers, error messages, version numbers, commands run).

Write 3 to 5 short search queries, each a few words, that together would find the records answering the question. Use different words from the question and from each other: synonyms, the specific names, identifiers, or terms the question implies, and the phrasing a record or a tool's output would likely use. Keep every name, identifier, and number the question gives. Do not answer the question.

Question: %s

Reply with the queries only, one per line, no numbering or commentary.`

// listMarker is a bullet or "1." / "1)" at the start of a line, so a
// query that starts with a number, flag, or dotfile keeps it.
var listMarker = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)])\s+`)

// parseRewrites reads a reply to queryRewritePrompt: one query per
// non-empty line, list markers and quotes trimmed, the question itself
// and duplicates dropped, at most maxRewrites.
func parseRewrites(reply, question string) []string {
	var out []string
	seen := map[string]bool{strings.ToLower(strings.TrimSpace(question)): true}
	for _, line := range strings.Split(reply, "\n") {
		q := listMarker.ReplaceAllString(line, "")
		q = strings.Trim(strings.TrimSpace(q), "\"'` ")
		if q == "" || len(q) > 300 {
			continue
		}
		k := strings.ToLower(q)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, q)
		if len(out) == maxRewrites {
			break
		}
	}
	return out
}

// rewrites asks the ranking model for the question's rewrites.
func (qe *QueryExpansion) rewrites(ctx context.Context, call modelCall, question string) ([]string, error) {
	if qe == nil || call == nil {
		return nil, nil
	}
	reply, err := call(ctx, fmt.Sprintf(queryRewritePrompt, question))
	if err != nil {
		return nil, err
	}
	rs := parseRewrites(reply, question)
	if qe.Max > 0 && len(rs) > qe.Max {
		rs = rs[:qe.Max]
	}
	return rs, nil
}

// fuse merges the question's recall with each rewrite's by weighted
// reciprocal rank, keeping depth facts. Only matches earn score: a
// recall's unmatched padding (small stores pad every recall with the
// same facts) would otherwise collect score from every rewrite. A fact
// counts as unmatched only when every recall that returned it had it
// unmatched, and every unmatched fact ranks below every matched one, in
// the order first seen.
func (qe *QueryExpansion) fuse(base types.RecallResult, others []types.RecallResult, depth int) types.RecallResult {
	if len(others) == 0 {
		return base
	}
	score := map[types.FactID]float64{}
	first := map[types.FactID]int{}
	byID := map[types.FactID]types.Fact{}
	matched := map[types.FactID]bool{}
	add := func(r types.RecallResult, w float64) {
		for i, f := range r.Facts {
			if _, ok := byID[f.ID]; !ok {
				byID[f.ID] = f
				first[f.ID] = len(first)
			}
			if !r.Unmatched[f.ID] {
				matched[f.ID] = true
				score[f.ID] += w / (expansionK + float64(i+1))
			}
		}
	}
	add(base, 1)
	for _, r := range others {
		add(r, qe.Weight)
	}
	ids := make([]types.FactID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if matched[ids[i]] != matched[ids[j]] {
			return matched[ids[i]]
		}
		if score[ids[i]] != score[ids[j]] {
			return score[ids[i]] > score[ids[j]]
		}
		return first[ids[i]] < first[ids[j]]
	})
	if depth > 0 && len(ids) > depth {
		ids = ids[:depth]
	}
	out := base
	out.Facts = make([]types.Fact, 0, len(ids))
	out.Unmatched = nil
	for _, id := range ids {
		out.Facts = append(out.Facts, byID[id])
		if !matched[id] {
			if out.Unmatched == nil {
				out.Unmatched = map[types.FactID]bool{}
			}
			out.Unmatched[id] = true
		}
	}
	return out
}

// recallExpanded is Recall for the question, fused with Recall for each
// rewrite (QueryExpansion). A failed rewrite recall is left out; a failed
// question recall fails the whole.
func (p *Pipeline) recallExpanded(qe *QueryExpansion, rewrites []string, question string, depth int, opts db.RecallOptions) (types.RecallResult, error) {
	base, err := p.DB.Recall(question, depth, 0, opts)
	if err != nil || qe == nil || len(rewrites) == 0 {
		return base, err
	}
	var others []types.RecallResult
	for _, q := range rewrites {
		if r, err := p.DB.Recall(q, depth, 0, opts); err == nil {
			others = append(others, r)
		}
	}
	return qe.fuse(base, others, depth), nil
}
