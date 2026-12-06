package qa

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// ReaderShortEnv names the environment variable the replays read to turn
// on Experiment.ReaderShort (ParseReaderShort gives its syntax). The qa
// package never reads it itself.
const ReaderShortEnv = "SHMEM_EXP_READER_SHORT"

// ParseReaderShort reads "1" (on) or "0" (off). An empty string is off.
func ParseReaderShort(v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("reader short %q: want 1 or 0", v)
	}
	return on, nil
}

// readerShort reports whether the setting is on.
func (e *Experiment) readerShort() bool { return e != nil && e.ReaderShort }

// uuidRe matches a UUID. tokenRe matches a generated key: an optional
// short lowercase prefix ("msg_", "agent-") and then 16 or more letters
// and digits in one run; opaqueToken also wants digits in it, which a
// word or a branch name does not have.
var (
	uuidRe  = regexp.MustCompile(`^(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	tokenRe = regexp.MustCompile(`^(?:[a-z]{1,8}[_-])?([A-Za-z0-9]{16,})$`)
)

// opaqueToken reports whether v is a generated key: tokenRe, with at
// least a fifth of the run digits.
func opaqueToken(v string) bool {
	m := tokenRe.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	digits := 0
	for _, r := range m[1] {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	return digits*5 >= len(m[1])
}

// boilerplateMeta reports whether a metadata entry is per-record
// boilerplate the reader gains nothing from: an identifier key (one ending
// in "_id"), a value that is only an identifier, or a flag that is false.
// Names, paths, branches, states, labels and links are kept.
func boilerplateMeta(k, v string) bool {
	v = strings.TrimSpace(v)
	switch {
	case strings.HasSuffix(strings.ToLower(k), "_id"):
		return true
	case uuidRe.MatchString(v):
		return true
	case opaqueToken(v):
		return true
	case strings.EqualFold(v, "false"):
		return true
	}
	return false
}

// shortFacts returns facts with boilerplate metadata removed from what the
// reader is shown. Structural keys (sessions, turns, stamps) are kept, so
// grouping, order and record references do not change; the facts' ids,
// times and content are untouched. Facts are copied where they change. A
// set whose only provenance is boilerplate is returned whole, so the
// context keeps its framing ("Records from" rather than "Conversation
// at").
func shortFacts(facts []types.Fact) []types.Fact {
	var out []types.Fact
	for i, f := range facts {
		var keep map[string]string
		for k, v := range f.Metadata {
			if isStructural(k) || !boilerplateMeta(k, v) {
				continue
			}
			if keep == nil {
				keep = make(map[string]string, len(f.Metadata))
				for k2, v2 := range f.Metadata {
					keep[k2] = v2
				}
			}
			delete(keep, k)
		}
		if keep == nil {
			continue
		}
		if out == nil {
			out = append([]types.Fact(nil), facts...)
		}
		out[i].Metadata = keep
	}
	if out == nil || (hasProvenance(facts) && !hasProvenance(out)) {
		return facts
	}
	return out
}

// originalRecords maps formatted records back to the facts they were
// formatted from, by id, so citations carry the facts' full metadata.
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
