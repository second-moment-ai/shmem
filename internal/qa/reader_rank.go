package qa

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// ReaderRankEnv and ReaderRankTopEnv name the environment variables the
// replays read to turn on Experiment.ReaderRank (ParseReaderRank gives
// their syntax). The qa package never reads them itself.
const (
	ReaderRankEnv    = "SHMEM_EXP_READER_RANK"
	ReaderRankTopEnv = "SHMEM_EXP_READER_RANK_TOP"
)

// readerRankDefaultTop is how many records the block lists when the size
// is not given.
const readerRankDefaultTop = 10

// readerRankSnippet is the longest line, in runes, the block shows for
// one record.
const readerRankSnippet = 160

// ParseReaderRank reads the setting ("1" on, "0" or empty off) and the
// block's size (a positive count; empty is readerRankDefaultTop). It
// returns the size, 0 when off.
func ParseReaderRank(on, top string) (int, error) {
	on = strings.TrimSpace(on)
	if on == "" {
		return 0, nil
	}
	ok, err := strconv.ParseBool(on)
	if err != nil {
		return 0, fmt.Errorf("reader rank %q: want 1 or 0", on)
	}
	if !ok {
		return 0, nil
	}
	top = strings.TrimSpace(top)
	if top == "" {
		return readerRankDefaultTop, nil
	}
	n, err := strconv.Atoi(top)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("reader rank top %q: want a positive count", top)
	}
	return n, nil
}

// readerRank returns the block's size, 0 when the setting is off.
func (e *Experiment) readerRank() int {
	if e == nil || e.ReaderRank <= 0 {
		return 0
	}
	return e.ReaderRank
}

// rankBlockHeader opens the block.
const rankBlockHeader = "Highest-ranked records (most relevant to the question first, by the retrieval ranking; each one appears in full, in date order, further below):"

// rankBlock lists the first top facts of ranked, the order retrieval left
// them in, by their record reference in records, with the date and the
// first non-empty line of each, truncated. A fact with no record is
// skipped. Empty when no fact has a record.
func rankBlock(ranked, records []types.Fact, top int) string {
	ref := make(map[types.FactID]int, len(records))
	for i, f := range records {
		ref[f.ID] = i + 1
	}
	lines := []string{rankBlockHeader}
	for _, f := range ranked {
		if len(lines) > top {
			break
		}
		n, ok := ref[f.ID]
		if !ok {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s %s %s", recordRef(n), f.Timestamp.Format("2006/01/02"), truncateRunes(firstLine(f.Content), readerRankSnippet)))
	}
	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
}

// firstLine is s's first line with text on it, trimmed.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}

// withRankBlock puts the block ahead of the chronological context, so
// both reader calls see it inside the context.
func withRankBlock(context string, ranked, records []types.Fact, top int) string {
	b := rankBlock(ranked, records, top)
	if b == "" {
		return context
	}
	return b + "\n\n" + context
}
