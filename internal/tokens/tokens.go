// Package tokens provides token estimation and budget-aware packing for shmem.
package tokens

import (
	"sort"

	"github.com/second-moment-ai/shmem/internal/types"
)

// TokenStats holds statistics about token counts across a set of texts.
type TokenStats struct {
	Count int     // Number of items
	Total int     // Total tokens
	Min   int     // Minimum tokens in a single item
	Max   int     // Maximum tokens in a single item
	Mean  float64 // Mean tokens per item
}

// NewTokenStats computes token statistics from a list of texts.
func NewTokenStats(texts []string) TokenStats {
	if len(texts) == 0 {
		return TokenStats{}
	}

	counts := make([]int, len(texts))
	total := 0
	minVal := int(^uint(0) >> 1) // max int
	maxVal := 0

	for i, t := range texts {
		c := types.EstimateTokens(t)
		counts[i] = c
		total += c
		if c < minVal {
			minVal = c
		}
		if c > maxVal {
			maxVal = c
		}
	}

	return TokenStats{
		Count: len(counts),
		Total: total,
		Min:   minVal,
		Max:   maxVal,
		Mean:  float64(total) / float64(len(counts)),
	}
}

// PackResult holds the result of a budget packing operation.
type PackResult[T any] struct {
	Items      []T
	TokensUsed int
}

// PackByBudget packs items into a token budget, maximizing total score.
//
// Strategies:
//   - "greedy": Sort by score/token ratio (best efficiency first)
//   - "topn":   Sort by score only (highest scoring first)
//
// Returns selected items and total tokens used.
func PackByBudget[T any](
	items []T,
	budget int,
	getTokens func(T) int,
	getScore func(T) float64,
	strategy string,
) ([]T, int) {
	if len(items) == 0 || budget <= 0 {
		return nil, 0
	}

	type scored struct {
		item   T
		score  float64
		tokens int
	}

	entries := make([]scored, len(items))
	for i, item := range items {
		entries[i] = scored{
			item:   item,
			score:  getScore(item),
			tokens: getTokens(item),
		}
	}

	if strategy == "greedy" {
		sort.Slice(entries, func(i, j int) bool {
			ratioI := entries[i].score / float64(maxInt(1, entries[i].tokens))
			ratioJ := entries[j].score / float64(maxInt(1, entries[j].tokens))
			return ratioI > ratioJ
		})
	} else {
		// topn: sort by score only
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].score > entries[j].score
		})
	}

	var selected []T
	used := 0
	for _, e := range entries {
		if used+e.tokens <= budget {
			selected = append(selected, e.item)
			used += e.tokens
		}
	}

	return selected, used
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
