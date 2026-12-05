package qa

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// SizeLimitEnv names the environment variable that changes or turns off
// the fact size limit Ask applies (ParseSizeLimit gives its syntax).
const SizeLimitEnv = "SHMEM_QA_SIZE_LIMIT"

// SizeLimit cuts every fact sent to the reader to at most Chars
// characters before the context budget fills, so the same token budget
// holds more facts: in a hook-captured store a few long facts (tool
// output, file dumps) would otherwise use up the budget. Because the cut
// only pays off where the token budget binds, BudgetPct also scales the
// shape-derived fact-count budget of every question type, so more facts
// are retrieved to fill the room the cut frees.
type SizeLimit struct {
	// Chars is the most characters one fact keeps (> 0). Lengths are
	// counted in bytes, so for non-ASCII text the cut keeps fewer
	// characters than Chars.
	Chars int `json:"chars"`
	// Mode is how a longer fact is cut: SizeLimitRelevant keeps the
	// passages that best match the question (SelectRelevantSlice),
	// SizeLimitHead keeps the head, SizeLimitHeadRelevant keeps a quarter
	// of Chars from the head and fills the rest with the best-matching
	// passages of what follows.
	Mode string `json:"mode"`
	// BudgetPct scales the shape-derived fact-count budget (100 is
	// unchanged). It never scales a caller's explicit max-facts or the
	// SHMEM_QA_MAX_FACTS override (see routeMaxFacts).
	BudgetPct int `json:"budget_pct"`
}

// Size limit modes.
const (
	SizeLimitRelevant     = "rel"
	SizeLimitHead         = "head"
	SizeLimitHeadRelevant = "headrel"
)

// defaultSizeLimit is what Ask applies when SHMEM_QA_SIZE_LIMIT is unset:
// each fact cut to its most question-relevant 4,000 characters and the
// fact-count budget doubled. In a retrieval study on labelled questions
// over real coding-agent stores, removing this setting from the best
// configuration lowered essential-fact recall by 13.8 points; it cost a
// median 2.7% more tokens sent, and LongMemEval evidence recall did not
// drop. That configuration had other experimental retrieval changes on;
// the gain on top of the plain defaults alone was not measured.
var defaultSizeLimit = SizeLimit{Chars: 4000, Mode: SizeLimitRelevant, BudgetPct: 200}

// sizeLimitOff is the SHMEM_QA_SIZE_LIMIT value that turns the limit off.
const sizeLimitOff = "off"

// ParseSizeLimit reads "chars[:mode[:budget_pct]]", for example "2000",
// "2000:head" or "4000:rel:150". The mode defaults to "rel" and the budget
// percentage to 100, so "4000" cuts facts without scaling the budget.
// "off" turns the limit off (nil); an empty string is defaultSizeLimit.
func ParseSizeLimit(v string) (*SizeLimit, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		d := defaultSizeLimit
		return &d, nil
	}
	if strings.EqualFold(v, sizeLimitOff) {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 3 {
		return nil, fmt.Errorf("size limit %q: want off or chars[:mode[:budget_pct]]", v)
	}
	n, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("size limit %q: chars must be a positive integer", v)
	}
	sl := &SizeLimit{Chars: n, Mode: SizeLimitRelevant, BudgetPct: 100}
	if len(parts) > 1 {
		switch m := strings.TrimSpace(parts[1]); m {
		case SizeLimitRelevant, SizeLimitHead, SizeLimitHeadRelevant:
			sl.Mode = m
		default:
			return nil, fmt.Errorf("size limit %q: mode must be rel, head or headrel", v)
		}
	}
	if len(parts) > 2 {
		p, err := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err != nil || p <= 0 {
			return nil, fmt.Errorf("size limit %q: budget percentage must be a positive integer", v)
		}
		sl.BudgetPct = p
	}
	return sl, nil
}

// sizeLimitFromEnv returns the size limit Ask applies: SHMEM_QA_SIZE_LIMIT
// when set, defaultSizeLimit otherwise, nil when turned off. An invalid
// value warns and falls back to the default.
func sizeLimitFromEnv() *SizeLimit {
	v := os.Getenv(SizeLimitEnv)
	sl, err := ParseSizeLimit(v)
	if err != nil {
		d := defaultSizeLimit
		warn.Warnf("config", "%s=%q is invalid (%v); using the default %s", SizeLimitEnv, v, err, &d)
		return &d
	}
	return sl
}

// String gives the setting in ParseSizeLimit's syntax, "off" for nil.
func (sl *SizeLimit) String() string {
	if sl == nil {
		return sizeLimitOff
	}
	return fmt.Sprintf("%d:%s:%d", sl.Chars, sl.Mode, sl.BudgetPct)
}

// scaleBudget returns the fact-count budget n under the setting.
func (sl *SizeLimit) scaleBudget(n int) int {
	if sl == nil || sl.BudgetPct <= 0 || sl.BudgetPct == 100 || n <= 0 {
		return n
	}
	return max(1, n*sl.BudgetPct/100)
}

// cut returns content cut to the setting's size for question.
func (sl *SizeLimit) cut(question, content string) string {
	if sl == nil || sl.Chars <= 0 || len(content) <= sl.Chars {
		return content
	}
	toTokens := func(chars int) int { return max(1, int(float64(chars)/3.5)) } // inverse of EstimateTokens
	switch sl.Mode {
	case SizeLimitHead:
		return headSlice(content, sl.Chars)
	case SizeLimitHeadRelevant:
		head := strings.TrimSpace(content[:snapEnd(content, sl.Chars/4)])
		rest := content[len(head):]
		tail := SelectRelevantSlice(question, rest, toTokens(sl.Chars-len(head)))
		if tail == "" {
			return head + "\n[…]"
		}
		return head + "\n[…]\n" + tail
	default:
		return SelectRelevantSlice(question, content, toTokens(sl.Chars))
	}
}

// snapEnd moves a cut at i back to the nearest whitespace within
// snapScan bytes, so the head does not end mid-token.
func snapEnd(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for j := i; j > i-snapScan && j > 0; j-- {
		if isSpace(s[j]) {
			return j
		}
	}
	return i
}

// cutFacts applies the size limit to every fact, returning a copy with
// the longer ones cut; facts itself when the setting is off. The stored
// facts are untouched.
func (sl *SizeLimit) cutFacts(question string, facts []types.Fact) []types.Fact {
	if sl == nil {
		return facts
	}
	out := make([]types.Fact, len(facts))
	for i, f := range facts {
		f.Content = sl.cut(question, f.Content)
		out[i] = f
	}
	return out
}
