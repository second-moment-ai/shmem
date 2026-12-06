package qa

import (
	"fmt"
	"strconv"
	"strings"
)

// ReaderFewshotEnv names the environment variable the replays read to turn
// on Experiment.ReaderFewshot (ParseReaderFewshot gives its syntax). The qa
// package never reads it itself.
const ReaderFewshotEnv = "SHMEM_EXP_READER_FEWSHOT"

// fewshotClause is the guidance Experiment.ReaderFewshot adds: three short
// worked examples of answers that cover every part of a question and cite
// the records each part rests on. The examples are invented and generic;
// their references are marked as not part of the context, so a model does
// not cite them.
const fewshotClause = `Below are three short examples of good answers: each covers every part of its question and cites the records each part rests on. They are invented to show the form only. Their records are not part of the context, and their references must never be cited. Follow the answer format the instructions above ask for (a line starting with "Answer: ", for instance, when they ask for one); the examples show only how to answer each part and cite.

Example 1
Records:
⟦1⟧ 2025/02/03 09:12 Moved the team retro to Thursdays.
⟦2⟧ 2025/02/10 16:40 The retro now runs 45 minutes, and Sam facilitates it.
Question: When is the retro, how long is it, and who runs it?
Answer: Thursdays ⟦1⟧, for 45 minutes, facilitated by Sam ⟦2⟧.

Example 2
Records:
⟦1⟧ 2025/04/01 11:05 Bought a cast-iron pan and a chef's knife.
⟦2⟧ 2025/04/20 18:30 Picked up a bread knife at the market.
⟦3⟧ 2025/05/02 10:00 Returned the cast-iron pan; it was too heavy.
Question: Which kitchen items did I buy in April, and do I still have all of them?
Answer: Three: a cast-iron pan and a chef's knife ⟦1⟧, and a bread knife ⟦2⟧. Not all of them: the pan was returned on 2025/05/02 ⟦3⟧.

Example 3
Records:
⟦1⟧ 2025/06/02 08:30 Started the database migration.
⟦2⟧ 2025/06/05 17:10 Migration finished; two tables needed a manual fix.
Question: How long did the migration take, and did anything go wrong?
Answer: About three days, from 2025/06/02 ⟦1⟧ to 2025/06/05 ⟦2⟧. Two tables needed a manual fix ⟦2⟧.`

// ParseReaderFewshot reads "1" (on) or "0" (off). An empty string is off.
func ParseReaderFewshot(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader fewshot %q: want 1 or 0", v)
	}
	return on, nil
}

// readerFewshot reports whether the setting is on.
func (e *Experiment) readerFewshot() bool { return e != nil && e.ReaderFewshot }

// withReaderFewshotClause puts fewshotClause just before the context block
// of a reader prompt (both of verify's calls) when the setting is on, and
// returns the prompt unchanged otherwise.
func (e *Experiment) withReaderFewshotClause(prompt string) string {
	if !e.readerFewshot() {
		return prompt
	}
	return withClauseBeforeContext(prompt, fewshotClause)
}

// withClauseBeforeContext puts clause just before the context block of a
// reader prompt. Every prompt type has its instructions first and the
// context after them, so the first context header is the prompt's own.
func withClauseBeforeContext(prompt, clause string) string {
	const open = "\n\nContext:\n"
	i := strings.Index(prompt, open)
	if i < 0 {
		return prompt + "\n\n" + clause
	}
	return prompt[:i] + "\n\n" + clause + prompt[i:]
}
