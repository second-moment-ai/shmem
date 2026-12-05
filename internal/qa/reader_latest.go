package qa

import (
	"fmt"
	"strconv"
	"strings"
)

// ReaderLatestEnv names the environment variable the replays read to turn
// on Experiment.ReaderLatest (ParseReaderLatest gives its syntax). The qa
// package never reads it itself.
const ReaderLatestEnv = "SHMEM_EXP_READER_LATEST"

// latestClause is the reader instruction Experiment.ReaderLatest adds. It
// rests on the dated record heads formatContextDated writes.
const latestClause = `Each record shows the date and time it was written. Where records disagree about the same thing, the most recently dated record holds: treat earlier records on that point as outdated and answer from the latest one. Records that do not conflict all still count.`

// ParseReaderLatest reads "1" (on) or "0" (off). An empty string is off.
func ParseReaderLatest(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader latest %q: want 1 or 0", v)
	}
	return on, nil
}

// readerLatest reports whether the setting is on.
func (e *Experiment) readerLatest() bool { return e != nil && e.ReaderLatest }

// withLatestClause puts latestClause just before the context block of a
// reader prompt. Every prompt type has the instructions first and the
// context after them, so the first context header is the prompt's own.
func withLatestClause(prompt string) string {
	const open = "\n\nContext:\n"
	i := strings.Index(prompt, open)
	if i < 0 {
		return prompt + "\n\n" + latestClause
	}
	return prompt[:i] + "\n\n" + latestClause + prompt[i:]
}
