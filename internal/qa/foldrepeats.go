package qa

import (
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// foldWindow is how close in time two copies of a fact must be to fold:
// close copies are one event captured twice (a hook and a transcript
// import, a message echoed back), while the same text hours or days apart
// is an event that happened again, which a "how many times" question
// counts.
const foldWindow = 10 * time.Minute

// foldRepeats drops facts that are exact repeats of another fact captured
// within foldWindow of it, so duplicate captures do not spend places and
// tokens that distinct facts could use. Two facts repeat each other when
// their text is the same after case-folding and collapsing whitespace:
// punctuation, signs, operators, numbers and word order all count, so
// "err == nil" and "err != nil" are distinct, and so are "-100" and
// "100". Of a set of copies, the newest is kept, in the place of the
// highest-ranked one; copies further apart than foldWindow are all kept.
func foldRepeats(facts []types.Fact) []types.Fact {
	if len(facts) < 2 {
		return facts
	}
	groups := make(map[uint64][]int, len(facts))
	for i, f := range facts {
		k := repeatKey(f.Content)
		groups[k] = append(groups[k], i)
	}
	drop := make([]bool, len(facts))
	put := map[int]int{} // a kept place → the copy that fills it
	for _, idx := range groups {
		if len(idx) < 2 {
			continue
		}
		// Newest first; equal times keep rank order.
		byTime := slices.Clone(idx)
		slices.SortStableFunc(byTime, func(a, b int) int { return facts[b].Timestamp.Compare(facts[a].Timestamp) })
		for len(byTime) > 0 {
			newest := byTime[0]
			n := 1
			for n < len(byTime) && facts[newest].Timestamp.Sub(facts[byTime[n]].Timestamp) <= foldWindow {
				n++
			}
			best := slices.Min(byTime[:n])
			for _, i := range byTime[:n] {
				drop[i] = i != best
			}
			put[best] = newest
			byTime = byTime[n:]
		}
	}
	out := make([]types.Fact, 0, len(facts))
	for i, f := range facts {
		if drop[i] {
			continue
		}
		if j, ok := put[i]; ok {
			f = facts[j]
		}
		out = append(out, f)
	}
	return out
}

// repeatKey is a hash of content case-folded, with each run of
// whitespace read as one space and leading and trailing space dropped.
func repeatKey(content string) uint64 {
	h := fnv.New64a()
	for i, w := range strings.Fields(strings.ToLower(content)) {
		if i > 0 {
			h.Write([]byte{' '})
		}
		h.Write([]byte(w))
	}
	return h.Sum64()
}

// repeatSet records facts by repeatKey and time, to tell whether another
// fact repeats one of them within foldWindow.
type repeatSet map[uint64][]time.Time

func (s repeatSet) add(f types.Fact) {
	k := repeatKey(f.Content)
	s[k] = append(s[k], f.Timestamp)
}

func (s repeatSet) repeats(f types.Fact) bool {
	for _, t := range s[repeatKey(f.Content)] {
		if d := t.Sub(f.Timestamp); d <= foldWindow && d >= -foldWindow {
			return true
		}
	}
	return false
}
