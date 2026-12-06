package qa

import (
	"fmt"
	"strconv"
	"strings"
)

// ReaderAbstainEnv names the environment variable the replays read to turn
// on Experiment.ReaderAbstain (ParseReaderAbstain gives its syntax). The qa
// package never reads it itself.
const ReaderAbstainEnv = "SHMEM_EXP_READER_ABSTAIN"

// abstainClause is the guidance Experiment.ReaderAbstain adds: abstain per
// part of the question, not on the whole of it. It narrows nothing in
// antiRefusalClause: a part the records imply is still answered by
// inference; only a part they say nothing about is named as missing.
const abstainClause = `When the question asks for several things, answer every part the records support, citing them. For a part that no record answers, say in a few words that the records do not mention it, rather than guessing it or filling it in from a record about something else. Never decline the whole question because one part is missing. A part the records only imply is not missing: give your best inference from them as usual.`

// ParseReaderAbstain reads "1" (on) or "0" (off). An empty string is off.
func ParseReaderAbstain(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader abstain %q: want 1 or 0", v)
	}
	return on, nil
}

// readerAbstain reports whether the setting is on.
func (e *Experiment) readerAbstain() bool { return e != nil && e.ReaderAbstain }

// withReaderAbstainClause puts abstainClause just before the context block
// of a reader prompt (both of verify's calls) when the setting is on, and
// returns the prompt unchanged otherwise.
func (e *Experiment) withReaderAbstainClause(prompt string) string {
	if !e.readerAbstain() {
		return prompt
	}
	return withClauseBeforeContext(prompt, abstainClause)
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
