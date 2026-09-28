package llm

import (
	"sort"
	"strings"
)

// MockLLM uses keyword-based scoring without any external LLM calls.
// Used for testing and keyword-only mode.
type MockLLM struct{}

// NewMockLLM creates a new MockLLM.
func NewMockLLM() *MockLLM { return &MockLLM{} }

func (m *MockLLM) GenerateSummary(factsText []string) (string, error) {
	// Join top keywords from all facts
	kw := make(map[string]int)
	for _, text := range factsText {
		for k := range ExtractKeywords(text) {
			kw[k]++
		}
	}

	type kwCount struct {
		kw    string
		count int
	}
	var sorted []kwCount
	for k, c := range kw {
		sorted = append(sorted, kwCount{k, c})
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].count > sorted[j].count })

	var parts []string
	for i, s := range sorted {
		if i >= 8 {
			break
		}
		parts = append(parts, s.kw)
	}
	return strings.Join(parts, ", "), nil
}

func (m *MockLLM) FindClosest(query string, candidates []string) (int, error) {
	bestIdx := 0
	bestScore := -1.0
	for i, c := range candidates {
		score := ScoreRelevanceSimple(query, c)
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	return bestIdx, nil
}

func (m *MockLLM) FindRelevant(query string, candidates []string) ([]int, error) {
	type scored struct {
		idx   int
		score float64
	}
	var results []scored
	for i, c := range candidates {
		score := ScoreRelevanceSimple(query, c)
		if score > 0 {
			results = append(results, scored{i, score})
		}
	}
	sort.Slice(results, func(i, j int) bool { return results[i].score > results[j].score })

	var indices []int
	for _, r := range results {
		indices = append(indices, r.idx)
	}
	return indices, nil
}

func (m *MockLLM) SplitIntoGroups(factsText []string, numGroups int) ([][]int, error) {
	maxPer := (len(factsText) + numGroups - 1) / numGroups
	minPer := maxPer / 2
	if minPer < 1 {
		minPer = 1
	}
	return ClusterByKeywords(factsText, maxPer, minPer), nil
}

func (m *MockLLM) Generate(prompt string) (string, error) {
	return "", ErrNotSupported
}

func (m *MockLLM) CanGenerate() bool { return false }

// MockEmbedder returns deterministic fixed-dimension embeddings for testing.
// Each character in the text increments the corresponding (mod Dim) bucket,
// producing a bag-of-chars histogram. Texts that share characters get higher
// cosine similarity — good enough to test ranking logic without a real model.
type MockEmbedder struct {
	Dim int // embedding dimension; defaults to 8
}

func (m *MockEmbedder) Embed(texts []string) ([][]float32, error) {
	dim := m.Dim
	if dim <= 0 {
		dim = 8
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		vec := make([]float32, dim)
		for _, ch := range t {
			vec[int(ch)%dim]++
		}
		out[i] = vec
	}
	return out, nil
}

// ModelID identifies the mock embedder for vector-persistence keying.
func (m *MockEmbedder) ModelID() string { return "mock" }
