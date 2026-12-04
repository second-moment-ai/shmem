package qa

import (
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Read-time relevant-passage selection via a format-agnostic sliding window.
//
// A large stored fact is reduced, for a given question, to the passages most
// relevant to that question — without touching what's stored. Rather than
// assume prose (word tokenization + English stopwords + paragraph splitting),
// we slide a fixed-size window over the raw bytes and score each position by
// character n-gram ("subtoken") overlap with the question. This works on code,
// logs, JSON, non-whitespace scripts, and partial/identifier matches alike.
// The top-scoring non-overlapping windows are assembled in original order,
// within a token budget, with elision markers between gaps.
//
// Scoring is distinct-gram coverage (how many of the question's distinct
// n-grams appear in the window), not raw count — so a window is rewarded for
// covering the question's *discriminative* subtokens rather than for repeating
// common grams like "the"/"ing" that appear everywhere. That keeps common
// short words from drowning the signal, with no language-specific stopword
// list.

const (
	// ngramN is the character n-gram size. 3 balances specificity against
	// tolerance for partial/identifier matches.
	ngramN = 3
	// windowChars is a candidate passage window's size.
	windowChars = 700
	// windowStride advances the window between score samples; smaller than
	// windowChars so a dense match isn't split across two samples.
	windowStride = windowChars / 4
	// snapScan bounds how far a window edge is nudged to a whitespace
	// boundary so passages don't begin or end mid-token.
	snapScan = 48
	// matchMargin is the context kept on either side of the matched span
	// when tightening a window to its actual matches.
	matchMargin = 120
)

type span struct{ start, end int }

// SelectRelevantSlice returns the passages of content most relevant to
// question, within maxTokens. Content that already fits is returned unchanged;
// content with no subtoken overlap falls back to the head (some context beats
// none).
func SelectRelevantSlice(question, content string, maxTokens int) string {
	grams := ngrams(question)
	weights := make(map[string]float64, len(grams))
	for g := range grams {
		weights[g] = 1
	}
	return selectWeightedSlice(weights, content, maxTokens)
}

// selectWeightedSlice is SelectRelevantSlice with a weight per gram: a
// window scores the summed weights of the distinct grams it contains.
// Grams with weight <= 0 are ignored. With every weight 1 it is exactly
// SelectRelevantSlice.
func selectWeightedSlice(grams map[string]float64, content string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	if types.EstimateTokens(content) <= maxTokens {
		return content
	}
	maxChars := int(float64(maxTokens) * 3.5) // inverse of EstimateTokens (chars/3.5)

	if len(grams) == 0 {
		return headSlice(content, maxChars)
	}

	// lc is a lowercased copy for case-insensitive matching. For ASCII/BMP
	// text ToLower preserves byte length, so lc indices map 1:1 to content.
	// If a rune's lowercase form changes length (rare), we emit from lc
	// instead of content to keep indices valid.
	lc := strings.ToLower(content)
	src := content
	if len(lc) != len(content) {
		src = lc
	}

	// Per-gram sorted match positions in lc, so each window can be scored by
	// binary search instead of a substring scan.
	gramPos := make(map[string][]int, len(grams))
	for g, w := range grams {
		if w <= 0 {
			continue
		}
		var pos []int
		for i := 0; ; {
			j := strings.Index(lc[i:], g)
			if j < 0 {
				break
			}
			pos = append(pos, i+j)
			i += j + 1
		}
		if len(pos) > 0 {
			gramPos[g] = pos
		}
	}
	if len(gramPos) == 0 {
		return headSlice(content, maxChars)
	}

	// Sum in a fixed gram order so float weights score the same every run.
	order := make([]string, 0, len(gramPos))
	for g := range gramPos {
		order = append(order, g)
	}
	sort.Strings(order)

	// Score every window position by weighted distinct-gram coverage.
	type win struct {
		start, end int
		score      float64
	}
	var wins []win
	n := len(lc)
	for start := 0; start < n; start += windowStride {
		end := start + windowChars
		if end > n {
			end = n
		}
		score := 0.0
		for _, g := range order {
			pos := gramPos[g]
			k := sort.SearchInts(pos, start)
			if k < len(pos) && pos[k] < end {
				score += grams[g]
			}
		}
		wins = append(wins, win{start, end, score})
		if end == n {
			break
		}
	}

	// Rank by coverage desc, earliest first on ties.
	sort.SliceStable(wins, func(i, j int) bool {
		if wins[i].score != wins[j].score {
			return wins[i].score > wins[j].score
		}
		return wins[i].start < wins[j].start
	})

	// Greedily take the best non-overlapping windows up to budget.
	var chosen []span
	used := 0
	for _, w := range wins {
		if w.score == 0 {
			continue
		}
		if overlapsAny(w.start, w.end, chosen) {
			continue
		}
		if used+(w.end-w.start) > maxChars && used > 0 {
			continue
		}
		chosen = append(chosen, span{w.start, w.end})
		used += w.end - w.start
		if used >= maxChars {
			break
		}
	}
	if len(chosen) == 0 {
		return headSlice(content, maxChars)
	}

	// Tighten each chosen window to the sub-span bounding its actual gram
	// matches (plus a little context margin), so an isolated match in a large
	// window doesn't drag in the whole window's worth of surrounding filler.
	for i := range chosen {
		chosen[i] = tightenToMatches(chosen[i], gramPos, matchMargin)
	}

	// Emit in original order, snapped to token boundaries, with elision gaps.
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].start < chosen[j].start })
	var b strings.Builder
	prevEnd := -1
	for _, s := range chosen {
		st, en := snapBounds(src, s.start, s.end)
		if st < prevEnd { // margins made spans touch/overlap — keep it contiguous
			st = prevEnd
		}
		if st >= en {
			continue
		}
		if prevEnd != -1 && st > prevEnd {
			b.WriteString("\n[…]\n")
		} else if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(strings.TrimSpace(src[st:en]))
		prevEnd = en
	}
	return strings.TrimSpace(b.String())
}

// ngrams returns the distinct character n-grams of s (lowercased,
// whitespace-collapsed). All-whitespace grams are skipped.
func ngrams(s string) map[string]bool {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	grams := make(map[string]bool)
	if len(s) == 0 {
		return grams
	}
	if len(s) < ngramN {
		grams[s] = true
		return grams
	}
	for i := 0; i+ngramN <= len(s); i++ {
		g := s[i : i+ngramN]
		if strings.TrimSpace(g) == "" {
			continue
		}
		grams[g] = true
	}
	return grams
}

// tightenToMatches shrinks a window to the span bounding the gram matches
// inside it, padded by margin on each side but never exceeding the window.
func tightenToMatches(w span, gramPos map[string][]int, margin int) span {
	lo, hi := -1, -1
	for _, pos := range gramPos {
		for k := sort.SearchInts(pos, w.start); k < len(pos) && pos[k] < w.end; k++ {
			if lo == -1 || pos[k] < lo {
				lo = pos[k]
			}
			if pos[k]+ngramN > hi {
				hi = pos[k] + ngramN
			}
		}
	}
	if lo == -1 {
		return w
	}
	s := lo - margin
	if s < w.start {
		s = w.start
	}
	e := hi + margin
	if e > w.end {
		e = w.end
	}
	return span{s, e}
}

func overlapsAny(start, end int, spans []span) bool {
	for _, s := range spans {
		if start < s.end && s.start < end {
			return true
		}
	}
	return false
}

// snapBounds nudges [start,end) outward to nearby whitespace (within snapScan)
// so passages don't begin or end mid-token.
func snapBounds(s string, start, end int) (int, int) {
	for i := 0; i < snapScan && start > 0 && !isSpace(s[start-1]); i++ {
		start--
	}
	for i := 0; i < snapScan && end < len(s) && !isSpace(s[end-1]); i++ {
		end++
	}
	return start, end
}

func isSpace(b byte) bool { return b == ' ' || b == '\n' || b == '\t' || b == '\r' }

// headSlice returns the head of content within maxChars, marking truncation.
func headSlice(content string, maxChars int) string {
	if len(content) <= maxChars {
		return content
	}
	return strings.TrimSpace(content[:maxChars]) + "\n[…]"
}
