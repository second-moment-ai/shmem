package llm

import (
	"strconv"
	"strings"
)

// parseFirstInt extracts the first integer from a response and clamps to [0, max).
func parseFirstInt(response string, max int) int {
	for _, word := range strings.Fields(strings.TrimSpace(response)) {
		cleaned := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, word)
		if cleaned == "" {
			continue
		}
		idx, err := strconv.Atoi(cleaned)
		if err != nil {
			continue
		}
		if idx < 0 {
			idx = 0
		}
		if idx >= max {
			idx = max - 1
		}
		return idx
	}
	return 0
}

// parseCommaInts parses a comma-separated list of integers, filtering to [0, max).
func parseCommaInts(response string, max int) []int {
	cleaned := strings.ReplaceAll(response, " ", "")
	parts := strings.Split(cleaned, ",")
	var result []int
	seen := make(map[int]bool)
	for _, part := range parts {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, part)
		if digits == "" {
			continue
		}
		idx, err := strconv.Atoi(digits)
		if err != nil {
			continue
		}
		if idx >= 0 && idx < max && !seen[idx] {
			result = append(result, idx)
			seen[idx] = true
		}
	}
	return result
}

// equalSplit distributes n items into numGroups groups as equally as possible.
func equalSplit(n, numGroups int) [][]int {
	groups := make([][]int, numGroups)
	for i := range groups {
		groups[i] = []int{}
	}
	for i := 0; i < n; i++ {
		groups[i%numGroups] = append(groups[i%numGroups], i)
	}
	return groups
}
