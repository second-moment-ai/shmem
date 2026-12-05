package qa

import (
	"hash/fnv"
	"slices"
	"strings"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/types"
)

// foldRepeats drops each fact that repeats a higher-ranked one, keeping
// rank order, so repeats (re-runs of one command, repeated status lines,
// copies of one message) do not spend places and tokens that distinct
// facts could use. Two facts repeat each other when their sets of word
// 3-shingles are equal after lowercasing, dropping punctuation, and
// reading every run of digits as "0", so counters, times and ids do not
// split a repeat. It also folds facts that differ only in their numbers
// (two status lines naming different pull requests): the setting the
// retrieval study measured.
func foldRepeats(facts []types.Fact) []types.Fact {
	if len(facts) < 2 {
		return facts
	}
	seen := make(map[uint64]bool, len(facts))
	out := facts[:0:0]
	for _, f := range facts {
		k := shingleKey(f.Content)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, f)
	}
	return out
}

// shingleKey is a hash of the set of content's word 3-shingles (of all
// its words when there are fewer than three), so two facts with the same
// set share a key. Words are runs of letters, digits and "_", lowercased,
// with every digit run read as "0".
func shingleKey(content string) uint64 {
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
	hash := func(ws []string) uint64 {
		h := fnv.New64a()
		for i, w := range ws {
			if i > 0 {
				h.Write([]byte{' '})
			}
			h.Write([]byte(w))
		}
		return h.Sum64()
	}
	const k = 3
	if len(words) < k {
		return hash(words)
	}
	set := make([]uint64, 0, len(words)-k+1)
	for i := 0; i+k <= len(words); i++ {
		set = append(set, hash(words[i:i+k]))
	}
	slices.Sort(set)
	set = slices.Compact(set)
	h := fnv.New64a()
	var buf [8]byte
	for _, x := range set {
		for i := range buf {
			buf[i] = byte(x >> (8 * i))
		}
		h.Write(buf[:])
	}
	return h.Sum64()
}
