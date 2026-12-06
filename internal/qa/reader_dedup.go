package qa

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// ReaderDedupEnv names the environment variable the replays read to turn
// on Experiment.ReaderDedup (ParseReaderDedup gives its syntax). The qa
// package never reads it itself.
const ReaderDedupEnv = "SHMEM_EXP_READER_DEDUP"

// readerDedupThreshold is the word-shingle Jaccard similarity at or above
// which two records in the reader's context are one group. Exact repeats
// (similarity 1) are what NearDup's usual setting already collapses before
// the budget is filled; this catches records that differ by a few words.
const readerDedupThreshold = 0.8

// ParseReaderDedup reads "1" (on) or "0" (off). An empty string is off.
func ParseReaderDedup(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader dedup %q: want 1 or 0", v)
	}
	return on, nil
}

// readerDedup returns the grouping the setting applies, nil when off: the
// newest record of each group is shown, in the group's place, with a note
// of how many similar records it stands for.
func (e *Experiment) readerDedup() *NearDup {
	if e == nil || !e.ReaderDedup {
		return nil
	}
	return &NearDup{Threshold: readerDedupThreshold, Newest: true, Note: true}
}

// originalRecords maps formatted records back to the facts they were
// formatted from, by id, so citations carry the facts as stored rather
// than with the note.
func originalRecords(records, facts []types.Fact) []types.Fact {
	byID := make(map[types.FactID]types.Fact, len(facts))
	for _, f := range facts {
		byID[f.ID] = f
	}
	out := make([]types.Fact, len(records))
	for i, r := range records {
		if f, ok := byID[r.ID]; ok {
			out[i] = f
		} else {
			out[i] = r
		}
	}
	return out
}
