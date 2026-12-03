package qa

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/types"
)

// NearDupEnv names the environment variable the replays read to turn on
// Experiment.NearDup (ParseNearDup gives its syntax). The qa package never
// reads it itself.
const NearDupEnv = "SHMEM_EXP_NEAR_DUP"

// NearDup collapses near-duplicate facts in the ranking before the budget
// is filled, so repeats (re-runs of the same command, repeated status
// lines, copies of one message) do not spend places and tokens that more
// distinct facts could use. Facts are compared in rank order; a fact whose
// word-shingle Jaccard similarity with an already kept fact reaches
// Threshold joins that fact's group and leaves the list. Each group keeps
// the place of its highest-ranked member.
type NearDup struct {
	// Threshold is the Jaccard similarity (0 < t <= 1) of two facts' word
	// 3-shingle sets, after lowercasing and replacing digit runs, at or
	// above which they are one group.
	Threshold float64 `json:"threshold"`
	// Newest, when set, shows the newest member of each group in the
	// group's place instead of the highest-ranked one.
	Newest bool `json:"newest,omitempty"`
	// Note, when set, appends a line to a group's shown fact saying how
	// many similar facts it stands for.
	Note bool `json:"note,omitempty"`
}

// NearDupCollapsed records one fact a group absorbed: ID left the list,
// Into is the fact shown in the group's place.
type NearDupCollapsed struct {
	ID   types.FactID `json:"id"`
	Into types.FactID `json:"into"`
}

// ParseNearDup reads "threshold[:newest][:note]", for example "0.9",
// "0.9:newest" or "1:note". An empty string is off (nil).
func ParseNearDup(v string) (*NearDup, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	parts := strings.Split(v, ":")
	t, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil || t <= 0 || t > 1 {
		return nil, fmt.Errorf("near dup %q: threshold must be in (0, 1]", v)
	}
	nd := &NearDup{Threshold: t}
	for _, p := range parts[1:] {
		switch strings.TrimSpace(p) {
		case "newest":
			nd.Newest = true
		case "note":
			nd.Note = true
		default:
			return nil, fmt.Errorf("near dup %q: options are newest and note", v)
		}
	}
	return nd, nil
}

// nearDup returns the experiment's setting, nil when off.
func (e *Experiment) nearDup() *NearDup {
	if e == nil || e.NearDup == nil || e.NearDup.Threshold <= 0 {
		return nil
	}
	return e.NearDup
}

// shingleSet returns the sorted, distinct hashes of content's word
// 3-shingles (one hash of all words when there are fewer than three).
// Words are runs of letters and digits, lowercased, with every digit run
// replaced by "0" so counters, times and ids do not split repeats.
func shingleSet(content string) []uint64 {
	var words []string
	var b strings.Builder
	inDigits := false
	flush := func() {
		if b.Len() > 0 {
			words = append(words, b.String())
			b.Reset()
		}
		inDigits = false
	}
	for _, r := range content {
		switch {
		case unicode.IsDigit(r):
			if !inDigits {
				b.WriteByte('0')
				inDigits = true
			}
		case unicode.IsLetter(r) || r == '_':
			b.WriteRune(unicode.ToLower(r))
			inDigits = false
		default:
			flush()
		}
	}
	flush()
	h := func(ws []string) uint64 {
		f := fnv.New64a()
		for i, w := range ws {
			if i > 0 {
				f.Write([]byte{' '})
			}
			f.Write([]byte(w))
		}
		return f.Sum64()
	}
	const k = 3
	if len(words) < k {
		return []uint64{h(words)}
	}
	out := make([]uint64, 0, len(words)-k+1)
	for i := 0; i+k <= len(words); i++ {
		out = append(out, h(words[i:i+k]))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// similarAtLeast reports whether the Jaccard similarity of two sorted,
// distinct sets reaches t.
func similarAtLeast(a, b []uint64, t float64) bool {
	small, large := len(a), len(b)
	if small > large {
		small, large = large, small
	}
	if float64(small) < t*float64(large) {
		return false
	}
	inter := 0
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] == b[j]:
			inter++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	union := len(a) + len(b) - inter
	return float64(inter) >= t*float64(union)
}

// collapse returns facts with near-duplicates folded into the
// highest-ranked member of their group, in rank order, and the facts that
// left the list.
func (nd *NearDup) collapse(facts []types.Fact) ([]types.Fact, []NearDupCollapsed) {
	if nd == nil || len(facts) < 2 {
		return facts, nil
	}
	type group struct {
		set     []uint64
		shown   int // index in facts of the member shown
		members []int
	}
	var groups []*group
	for i, f := range facts {
		s := shingleSet(f.Content)
		var into *group
		for _, g := range groups {
			if similarAtLeast(s, g.set, nd.Threshold) {
				into = g
				break
			}
		}
		if into == nil {
			groups = append(groups, &group{set: s, shown: i, members: []int{i}})
			continue
		}
		into.members = append(into.members, i)
		if nd.Newest && f.Timestamp.After(facts[into.shown].Timestamp) {
			into.shown = i
		}
	}
	if len(groups) == len(facts) {
		return facts, nil
	}
	out := make([]types.Fact, 0, len(groups))
	var gone []NearDupCollapsed
	for _, g := range groups {
		f := facts[g.shown]
		for _, m := range g.members {
			if m != g.shown {
				gone = append(gone, NearDupCollapsed{ID: facts[m].ID, Into: f.ID})
			}
		}
		if nd.Note && len(g.members) > 1 {
			f.Content += fmt.Sprintf("\n[+%d similar facts not shown]", len(g.members)-1)
		}
		out = append(out, f)
	}
	return out, gone
}
