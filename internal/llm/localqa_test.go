package llm

import "testing"

func TestQAIsLocal(t *testing.T) {
	for _, k := range append(append([]string{}, QAProviderChain...),
		"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY", "OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY") {
		t.Setenv(k, "")
	}
	if QAIsLocal() {
		t.Error("with nothing configured there is no Ollama fallback to warn about")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	if QAIsLocal() {
		t.Error("an API key in the environment means QA isn't local")
	}
	t.Setenv("SHMEM_QA_PROVIDER", "Ollama")
	if !QAIsLocal() {
		t.Error("an explicit ollama setting, in any case, is local even with a key set")
	}
}
