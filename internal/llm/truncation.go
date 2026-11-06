// Package llm — output truncation.
//
// Every provider reports why generation stopped: Anthropic's stop_reason,
// OpenAI's finish_reason, Gemini's finishReason, Ollama's done_reason. When
// that reason says the model ran out of output budget, the text we got back
// is the first part of an answer, not an answer. Passing it on as if it were
// complete is worse than failing: `shmem ask` prints a sentence that stops
// halfway, and a distilled summary that ends mid-thought gets stored and
// shared. Models that always think make this common, since reasoning tokens
// count against the same budget as the answer.
//
// So a truncated response is an error, *TruncatedError, which matches
// ErrTruncated under errors.Is and carries the partial text for the few
// callers that can use it (see AcceptTruncated).
package llm

import (
	"errors"
	"fmt"
	"strings"
)

// ErrTruncated is matched (via errors.Is) by every *TruncatedError.
var ErrTruncated = errors.New("model output truncated at the output-token limit")

// EnvQAMaxTokens overrides the QA slot's output-token budget.
const EnvQAMaxTokens = "SHMEM_QA_MAX_TOKENS"

// TruncatedError reports that a model stopped because it hit its output
// limit (or ran out of context window) rather than finishing its answer.
type TruncatedError struct {
	Provider  string // "anthropic", "openai", …
	Model     string
	Role      Role
	MaxTokens int    // the output budget we sent, 0 when not sent
	Reason    string // the provider's own stop reason, verbatim
	Partial   string // whatever text the model produced before stopping
}

// Is makes errors.Is(err, ErrTruncated) true. A truncation that produced
// no text at all also matches ErrOutputBudgetExhausted, which predates this
// type and which callers already use to mean "the model answered nothing".
func (e *TruncatedError) Is(target error) bool {
	if target == ErrTruncated {
		return true
	}
	return target == ErrOutputBudgetExhausted && strings.TrimSpace(e.Partial) == ""
}

func (e *TruncatedError) Error() string {
	var b strings.Builder
	budget := "its output limit"
	if e.MaxTokens > 0 {
		budget = fmt.Sprintf("its %d-token output limit", e.MaxTokens)
	}
	if e.Reason == "model_context_window_exceeded" {
		budget = "the end of its context window"
	}
	fmt.Fprintf(&b, "%s model %s stopped at %s before finishing (stop reason %q)", e.Provider, e.Model, budget, e.Reason)
	if strings.TrimSpace(e.Partial) == "" {
		b.WriteString(" and produced no answer; models that reason before answering can spend the whole budget thinking")
	} else {
		b.WriteString("; the incomplete answer was discarded")
	}
	if e.Role == RoleQA {
		fmt.Fprintf(&b, "\n  fix: raise %s in %s (a model that thinks by default needs several thousand tokens), or choose a model that reasons less via SHMEM_QA_MODEL",
			EnvQAMaxTokens, envFileHint())
	}
	return b.String()
}

func newTruncatedError(id providerIdentity, maxTokens int, reason, partial string) *TruncatedError {
	return &TruncatedError{
		Provider:  id.provider,
		Model:     id.model,
		Role:      id.role,
		MaxTokens: maxTokens,
		Reason:    reason,
		Partial:   partial,
	}
}

// AcceptTruncated turns a truncation error back into its partial text. It
// is for callers that validate the output themselves and would rather work
// with an incomplete response than none, such as a parser that falls back
// when the text does not parse. Any other error is returned unchanged.
func AcceptTruncated(out string, err error) (string, error) {
	var te *TruncatedError
	if errors.As(err, &te) {
		return te.Partial, nil
	}
	return out, err
}
