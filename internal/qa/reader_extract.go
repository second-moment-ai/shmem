package qa

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ReaderExtractEnv names the environment variable the replays read to turn
// on Experiment.ReaderExtract (ParseReaderExtract gives its syntax). The
// qa package never reads it itself.
const ReaderExtractEnv = "SHMEM_EXP_READER_EXTRACT"

// ReaderExtract answers in two calls. The first sees the whole context and
// lists, for each part of the question, the references of the records
// that answer it; its reply is short. The second is the production
// prompt over only the listed records, plus Span records on either side
// of each in context order (the turns around it, since the context is
// sorted by date, session and turn). A first call that lists no valid
// record, or fails, falls back to the production prompt over the whole
// context.
type ReaderExtract struct {
	// Span is how many neighbouring records on each side of a listed one
	// are also kept (>= 0).
	Span int `json:"span"`
}

// maxExtractSpan bounds Span: past a few turns the subset stops being a
// subset.
const maxExtractSpan = 10

// ParseReaderExtract reads the span, for example "0" (only the listed
// records) or "1". An empty string is off (nil).
func ParseReaderExtract(v string) (*ReaderExtract, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > maxExtractSpan {
		return nil, fmt.Errorf("reader extract %q: want a span from 0 to %d", v, maxExtractSpan)
	}
	return &ReaderExtract{Span: n}, nil
}

// readerExtract returns the setting, nil when off.
func (e *Experiment) readerExtract() *ReaderExtract {
	if e == nil {
		return nil
	}
	return e.ReaderExtract
}

// extractInstructions open the first call's prompt.
const extractInstructions = `Below are numbered records and a question. Do not answer the question yet. Find the records that answer it.

Split the question into the separate things it asks. For each, write one line: a few words naming that part, a colon, then the references of every record that helps answer it, copied exactly, for example:
- when the change shipped: ⟦4⟧⟦17⟧
Include records that answer a part only together with others, and records that show a later change to an earlier answer. Write "none" after a part no record answers. Write only these lines.`

// extractPrompt is the first call's prompt.
func extractPrompt(question, context, today string) string {
	dateLine := ""
	if today != "" {
		dateLine = fmt.Sprintf("\nToday's date is %s.\n", today)
	}
	return fmt.Sprintf(`%s
%s
Context:
%s

Question: %s

Parts and records:`, extractInstructions, dateLine, context, question)
}

// extractSelect returns the 0-based indexes of the records reply lists,
// with span neighbours on either side, in context order, for n records.
func extractSelect(reply string, n, span int) []int {
	listed := refOrder(reply, func(i int) bool { return i >= 1 && i <= n })
	keep := make(map[int]bool, len(listed)*(2*span+1))
	for _, r := range listed {
		for i := r - 1 - span; i <= r-1+span; i++ {
			if i >= 0 && i < n {
				keep[i] = true
			}
		}
	}
	out := make([]int, 0, len(keep))
	for i := range keep {
		out = append(out, i)
	}
	sort.Ints(out)
	return out
}

// extractThenAnswer runs the two calls and returns the answering call's
// completion and the records its context numbers. prompt is the
// production prompt over context and records, used on fallback.
func (p *Pipeline) extractThenAnswer(ex *ReaderExtract, prompt, question, context string, records []types.Fact, today string, pt QuestionType, exp *Experiment, asker []string, names func(string) string, own ownership) (llm.Completion, []types.Fact, error) {
	first, err := llm.CompleteOrGenerate(p.LLM, extractPrompt(question, context, today))
	if err != nil {
		c, err := llm.CompleteOrGenerate(p.LLM, prompt)
		return c, records, err
	}
	idx := extractSelect(first.Text, len(records), ex.Span)
	if len(idx) == 0 {
		c, err := llm.CompleteOrGenerate(p.LLM, prompt)
		return c, records, err
	}
	subset := make([]types.Fact, len(idx))
	for i, j := range idx {
		subset[i] = records[j]
	}
	ctx2, recs2 := formatContext(subset, 0, asker, names, own, true)
	c, err := llm.CompleteOrGenerate(p.LLM, exp.stripAntiRefusal(BuildCitedPrompt(question, ctx2, pt, today, exp.concisePrompt())))
	return c, recs2, err
}
