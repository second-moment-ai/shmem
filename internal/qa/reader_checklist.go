package qa

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ReaderChecklistEnv names the environment variable the replays read to
// turn on Experiment.ReaderChecklist (ParseReaderChecklist gives its
// syntax). The qa package never reads it itself.
const ReaderChecklistEnv = "SHMEM_EXP_READER_CHECKLIST"

// checklistMarker opens the part of a checklist reply that is kept.
const checklistMarker = "Final answer:"

// checklistClause is the reader instruction Experiment.ReaderChecklist
// adds. The worked parts are scratch work: checklistFinal keeps only what
// follows the marker, so the final answer has to carry every part itself.
const checklistClause = `Before you answer, work through the question in parts. Start with a line "Parts:" and under it list each separate thing the question asks, one per line; after each, answer that part from the records, citing them, or say that no record answers it. Then write a line "` + checklistMarker + `" and after it the complete answer to the question, covering every part the records answer and citing the records as instructed. Only the text after "` + checklistMarker + `" is shown to the user, so it must stand on its own and must not refer to the parts above it.`

// ParseReaderChecklist reads "1" (on) or "0" (off). An empty string is
// off.
func ParseReaderChecklist(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader checklist %q: want 1 or 0", v)
	}
	return on, nil
}

// readerChecklist reports whether the setting is on.
func (e *Experiment) readerChecklist() bool { return e != nil && e.ReaderChecklist }

// withChecklistClause puts checklistClause just before the context block
// of a reader prompt. Every prompt type has the instructions first and the
// context after them, so the first context header is the prompt's own.
func withChecklistClause(prompt string) string {
	const open = "\n\nContext:\n"
	i := strings.Index(prompt, open)
	if i < 0 {
		return prompt + "\n\n" + checklistClause
	}
	return prompt[:i] + "\n\n" + checklistClause + prompt[i:]
}

// checklistMarkerRe matches the marker line as models write it: any case,
// and wrapped in markdown emphasis or a heading.
var checklistMarkerRe = regexp.MustCompile(`(?im)^[ \t]*(?:#{1,6}[ \t]*)?[*_]{0,2}final answer[*_]{0,2}:[*_]{0,2}`)

// checklistFinal is the part of a checklist reply after its last marker,
// trimmed. A reply with no marker, or nothing after it (one cut off at
// the output limit, say), is kept whole.
func checklistFinal(reply string) string {
	locs := checklistMarkerRe.FindAllStringIndex(reply, -1)
	if len(locs) == 0 {
		return reply
	}
	final := strings.TrimSpace(reply[locs[len(locs)-1][1]:])
	if final == "" {
		return reply
	}
	return final
}
