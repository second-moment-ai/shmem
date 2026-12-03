package qa

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// SizeLimitEnv names the environment variable the replays read to turn on
// Experiment.SizeLimit (ParseSizeLimit gives its syntax). The qa package
// never reads it itself.
const SizeLimitEnv = "SHMEM_EXP_SIZE_LIMIT"

// SizeLimit cuts every fact sent to the reader to at most Chars
// characters before the context budget fills, so the same token budget
// holds more facts. BudgetPct, when not 100, scales the fact-count budget
// of every question type by that percentage, since a cut that only lets
// the token budget hold more facts gains nothing where the count binds.
type SizeLimit struct {
	// Chars is the most characters one fact keeps (> 0).
	Chars int `json:"chars"`
	// Mode is how a longer fact is cut: SizeLimitRelevant keeps the
	// passages that best match the question (SelectRelevantSlice),
	// SizeLimitHead keeps the head, SizeLimitHeadRelevant keeps a quarter
	// of Chars from the head and fills the rest with the best-matching
	// passages of what follows.
	Mode string `json:"mode"`
	// BudgetPct scales the fact-count budget (100 is unchanged).
	BudgetPct int `json:"budget_pct"`
}

// Size limit modes.
const (
	SizeLimitRelevant     = "rel"
	SizeLimitHead         = "head"
	SizeLimitHeadRelevant = "headrel"
)

// ParseSizeLimit reads "chars[:mode[:budget_pct]]", for example "2000",
// "2000:head" or "2000:rel:150". The mode defaults to "rel" and the budget
// percentage to 100. An empty string is off (nil).
func ParseSizeLimit(v string) (*SizeLimit, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	if len(parts) > 3 {
		return nil, fmt.Errorf("size limit %q: want chars[:mode[:budget_pct]]", v)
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

// sizeLimit returns the experiment's setting, nil when off.
func (e *Experiment) sizeLimit() *SizeLimit {
	if e == nil || e.SizeLimit == nil || e.SizeLimit.Chars <= 0 {
		return nil
	}
	return e.SizeLimit
}

// scaleBudget returns the fact-count budget under the setting.
func (sl *SizeLimit) scaleBudget(n int) int {
	if sl == nil || sl.BudgetPct <= 0 || sl.BudgetPct == 100 || n <= 0 {
		return n
	}
	return max(1, n*sl.BudgetPct/100)
}

// cut returns content cut to the setting's size for question.
func (sl *SizeLimit) cut(question, content string) string {
	if sl == nil || len(content) <= sl.Chars {
		return content
	}
	toTokens := func(chars int) int { return max(1, int(float64(chars)/3.5)) }
	switch sl.Mode {
	case SizeLimitHead:
		return headSlice(content, sl.Chars)
	case SizeLimitHeadRelevant:
		h := sl.Chars / 4
		head := strings.TrimSpace(content[:snapEnd(content, h)])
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
		if s[j] == ' ' || s[j] == '\n' || s[j] == '\t' {
			return j
		}
	}
	return i
}

// cutFacts applies the size limit to every fact, returning a copy with
// the longer ones cut. facts itself when the setting is off.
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
