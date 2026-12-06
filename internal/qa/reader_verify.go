package qa

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// ReaderVerifyEnv names the environment variable the replays read to turn
// on Experiment.ReaderVerify (ParseReaderVerify gives its syntax). The qa
// package never reads it itself.
const ReaderVerifyEnv = "SHMEM_EXP_READER_VERIFY"

// ParseReaderVerify reads "1" (on) or "0" (off). An empty string is off.
func ParseReaderVerify(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader verify %q: want 1 or 0", v)
	}
	return on, nil
}

// readerVerify reports whether the setting is on.
func (e *Experiment) readerVerify() bool { return e != nil && e.ReaderVerify }

// verifyInstructions open the second call's prompt.
const verifyInstructions = `Below are numbered records, a question, and a draft answer written from those records. Revise the draft:
1. Check each statement in the draft against the records it cites. Drop or correct any statement those records do not support.
2. Look through the records for anything that answers a part of the question the draft missed or left vague, and add it, citing the records.
3. Keep every statement the records support. Do not shorten the draft for its own sake.

Write only the revised answer, in the same form as the draft (keep a line starting with "Answer: " if the draft has one), with record references after the statements they support. Do not mention the draft, the checking, or what you changed.`

// verifyPrompt is the second call's prompt: the instructions, the date,
// the production guidance (anti-refusal, citations, stamps), the same
// context the draft was written from, the question and the draft with its
// record references as the model wrote them, so they still name the
// records of this context.
func verifyPrompt(question, context, draft, today string, exp *Experiment) string {
	dateLine := ""
	if today != "" {
		dateLine = fmt.Sprintf("\nToday's date is %s.\n", today)
	}
	guidance := antiRefusalClause + "\n\n" + citationClause + "\n\n" + stampClause
	p := fmt.Sprintf(`%s
%s
%s

Context:
%s

Question: %s

Draft answer:
%s

Revised answer:`, verifyInstructions, dateLine, guidance, context, question, strings.TrimSpace(draft))
	return exp.stripAntiRefusal(p)
}

// verifyMaxTokensCap bounds the second call's output limit: the smallest
// output maximum among the Claude models the reader runs on.
const verifyMaxTokensCap = 64000

// verifyMaxTokens is the second call's output limit: twice the first
// call's, capped at verifyMaxTokensCap. The revision restates the draft and
// adds to it, so it needs more room than the draft had. 0 (the first
// call's limit is unknown) keeps the client's own limit.
func verifyMaxTokens(first int) int {
	if first <= 0 {
		return 0
	}
	return min(2*first, verifyMaxTokensCap)
}

// verifyDraft runs the second call on draft, the first call's completion,
// and returns its completion. A draft cut off at the output limit or
// empty, a failed second call and an empty revision all keep the draft.
func (p *Pipeline) verifyDraft(draft llm.Completion, question, context, today string, exp *Experiment) llm.Completion {
	if draft.Truncated || strings.TrimSpace(draft.Text) == "" {
		return draft
	}
	rev, err := llm.CompleteWithLimit(p.LLM, exp.withReaderFewshotClause(verifyPrompt(question, context, draft.Text, today, exp)), verifyMaxTokens(draft.MaxTokens))
	if err != nil || strings.TrimSpace(rev.Text) == "" {
		return draft
	}
	rev.Text = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rev.Text), "Revised answer:"))
	return rev
}
