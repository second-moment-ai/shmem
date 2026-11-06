package llm

import (
	"fmt"
	"strings"
)

// LocalQANote is the warning shown wherever answers come from a local
// Ollama model. The models a typical laptop can run answer slowly and
// noticeably worse than cloud models, and weak answers are easy to
// mistake for shmem itself not working, so every surface that produces
// or reports answers says so. It warns rather than refuses: local-only
// is a legitimate choice for privacy or offline use.
const LocalQANote = "answers come from a local model, which on most laptops is slow and noticeably worse than a cloud model"

// QAIsLocal reports whether the configured QA provider is Ollama. With
// nothing configured there is no implicit Ollama fallback: ask adopts a
// provider in qasetup's order, answers through a remote, or says none was
// found. Surfaces that report configuration use it; surfaces that answer
// use IsLocal on the LLM they actually built.
func QAIsLocal() bool {
	p, _ := FirstEnv(QAProviderChain...)
	return strings.EqualFold(p, "ollama")
}

// IsLocal reports whether l answers with a local Ollama model. It
// catches a configured cloud provider that failed to build and fell
// back to a local routing model.
func IsLocal(l LLM) bool {
	_, ok := l.(*OllamaLLM)
	return ok
}

// LocalQAAdvice says how to switch to a cloud model, for the surfaces
// with room for it.
func LocalQAAdvice(envFile string) string {
	return fmt.Sprintf("For better answers, add an API key to %s (e.g. ANTHROPIC_API_KEY=...) and set SHMEM_QA_PROVIDER=anthropic (or openai, gemini, openrouter).", envFile)
}
