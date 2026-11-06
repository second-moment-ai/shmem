package llm

import "fmt"

// LocalQANote is the warning shown wherever answers come from a local
// Ollama model. The models a typical laptop can run answer slowly and
// noticeably worse than cloud models, and weak answers are easy to
// mistake for shmem itself not working, so every surface that produces
// or reports answers says so. It warns rather than refuses: local-only
// is a legitimate choice for privacy or offline use.
const LocalQANote = "answers come from a local model, which on most laptops is slow and noticeably worse than a cloud model"

// QAIsLocal reports whether QA synthesis resolves to Ollama, whether
// configured explicitly or as the fallback when no provider or API key
// is set.
func QAIsLocal() bool {
	p, _ := FirstEnv(QAProviderChain...)
	if p == "" {
		p = detectProvider()
	}
	return p == "" || p == "ollama"
}

// LocalQAAdvice says how to switch to a cloud model, for the surfaces
// with room for it.
func LocalQAAdvice(envFile string) string {
	return fmt.Sprintf("For better answers, add an API key to %s (e.g. ANTHROPIC_API_KEY=...) and set SHMEM_QA_PROVIDER=anthropic (or openai, gemini, openrouter).", envFile)
}
