// Package llm defines the LLM interface and implementations for shmem.
package llm

import "errors"

// ErrNotSupported is returned when an LLM doesn't support an operation.
var ErrNotSupported = errors.New("operation not supported by this LLM")

// LLM abstracts language model operations used by shmem.
type LLM interface {
	// GenerateSummary creates a short topic-phrase summary from fact texts.
	GenerateSummary(factsText []string) (string, error)

	// FindClosest selects the single most relevant candidate for a query.
	FindClosest(query string, candidates []string) (int, error)

	// FindRelevant selects multiple relevant candidates for a query.
	FindRelevant(query string, candidates []string) ([]int, error)

	// SplitIntoGroups partitions fact texts into numGroups semantic groups.
	SplitIntoGroups(factsText []string, numGroups int) ([][]int, error)

	// Generate produces free-form text from a prompt. May return ErrNotSupported.
	Generate(prompt string) (string, error)

	// CanGenerate returns true if this LLM supports free-form generation.
	CanGenerate() bool
}

// Completion is free-form output plus whether it was cut off.
type Completion struct {
	Text string
	// Truncated reports that the model stopped at its output-token
	// limit, so Text ends mid-answer.
	Truncated bool
	// MaxTokens is the output-token limit the request ran under.
	MaxTokens int
}

// Completer is implemented by LLMs that can report whether a generation
// stopped at the output-token limit. Generate drops that signal, and a
// cut-off answer then reads as a finished one.
type Completer interface {
	Complete(prompt string) (Completion, error)
}
