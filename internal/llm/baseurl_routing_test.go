package llm

import "testing"

// SHMEM_OPENAI_BASE_URL belongs to the openai provider. An Ollama answer,
// routing, or scan model must keep using SHMEM_OLLAMA_URL, so that Ollama for
// answers and an OpenAI-compatible endpoint for embeddings can be combined.
func TestFromEnv_OllamaIgnoresOpenAIBaseURL(t *testing.T) {
	for _, k := range []string{
		"SHMEM_QA_PROVIDER", "SHMEM_PROVIDER", "SHMEM_LLM_PROVIDER", "SHMEM_SCAN_PROVIDER",
		"SHMEM_QA_MODEL", "SHMEM_MODEL", "SHMEM_LLM_MODEL", "SHMEM_SCAN_MODEL",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_PROVIDER", "ollama")
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:11999")
	t.Setenv("SHMEM_OPENAI_BASE_URL", "http://127.0.0.1:9999/v1")

	for name, build := range map[string]func() (LLM, error){
		"qa":      NewQALLMFromEnv,
		"routing": NewLLMFromEnv,
		"scan":    NewScanLLMFromEnv,
	} {
		l, err := build()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		o, ok := l.(*OllamaLLM)
		if !ok {
			t.Fatalf("%s: got %T, want *OllamaLLM", name, l)
		}
		if o.BaseURL != "http://127.0.0.1:11999" {
			t.Errorf("%s: Ollama BaseURL = %q, want SHMEM_OLLAMA_URL", name, o.BaseURL)
		}
	}
}

// The openai provider still honors SHMEM_OPENAI_BASE_URL.
func TestFromEnv_OpenAIUsesOpenAIBaseURL(t *testing.T) {
	t.Setenv("SHMEM_QA_PROVIDER", "openai")
	t.Setenv("SHMEM_QA_MODEL", "gpt-test")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("SHMEM_OPENAI_BASE_URL", "http://127.0.0.1:9999/v1")
	l, err := NewQALLMFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	o, ok := l.(*OpenAILLM)
	if !ok {
		t.Fatalf("got %T, want *OpenAILLM", l)
	}
	if o.BaseURL != "http://127.0.0.1:9999/v1" {
		t.Errorf("OpenAI BaseURL = %q, want SHMEM_OPENAI_BASE_URL", o.BaseURL)
	}
}

func TestOpenAIBaseURLFor(t *testing.T) {
	t.Setenv("SHMEM_OPENAI_BASE_URL", "http://127.0.0.1:9999/v1")
	for p, want := range map[string]string{
		"openai": "http://127.0.0.1:9999/v1", "OpenAI": "http://127.0.0.1:9999/v1",
		"ollama": "", "": "", "anthropic": "", "openrouter": "",
	} {
		if got := OpenAIBaseURLFor(p); got != want {
			t.Errorf("OpenAIBaseURLFor(%q) = %q, want %q", p, got, want)
		}
	}
}
