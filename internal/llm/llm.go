// Package llm defines the LLM interface and implementations for shmem.
package llm

import (
	"errors"
	"fmt"
)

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

// CompleteOrGenerate generates with l, keeping the truncation signal when
// l is a Completer.
func CompleteOrGenerate(l LLM, prompt string) (Completion, error) {
	if c, ok := l.(Completer); ok {
		return c.Complete(prompt)
	}
	text, err := l.Generate(prompt)
	return Completion{Text: text}, err
}

// LimitCompleter is a Completer that can run one call under a different
// output-token limit than its own.
type LimitCompleter interface {
	CompleteWithLimit(prompt string, maxTokens int) (Completion, error)
}

// CompleteWithLimit generates with l under an output limit of maxTokens
// when l is a LimitCompleter, and under l's own limit otherwise.
func CompleteWithLimit(l LLM, prompt string, maxTokens int) (Completion, error) {
	if c, ok := l.(LimitCompleter); ok {
		return c.CompleteWithLimit(prompt, maxTokens)
	}
	return CompleteOrGenerate(l, prompt)
}

// TruncationNote is appended to an answer that stopped at its output
// limit, or "" when c was not truncated. Without it a cut-off answer reads
// as a finished one.
func (c Completion) TruncationNote() string {
	if !c.Truncated {
		return ""
	}
	if c.MaxTokens <= 0 {
		// Ollama: shmem sets no limit, so the server's or model's applied.
		return "\n\n[answer truncated: reached the model's output limit. Ask a narrower question.]"
	}
	return fmt.Sprintf("\n\n[answer truncated: reached the %d-token output limit. Ask a narrower question, or raise SHMEM_QA_MAX_TOKENS.]", c.MaxTokens)
}
