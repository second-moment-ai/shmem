package llm

import "testing"

func TestFirstEnvPrecedence(t *testing.T) {
	t.Run("role-specific beats general", func(t *testing.T) {
		t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
		t.Setenv("SHMEM_PROVIDER", "openai")
		t.Setenv("SHMEM_LLM_PROVIDER", "ollama")
		v, from := FirstEnv("SHMEM_QA_PROVIDER", "SHMEM_PROVIDER", "SHMEM_LLM_PROVIDER")
		if v != "anthropic" || from != "SHMEM_QA_PROVIDER" {
			t.Errorf("got %q from %q, want anthropic from SHMEM_QA_PROVIDER", v, from)
		}
	})

	t.Run("general pair covers both roles", func(t *testing.T) {
		t.Setenv("SHMEM_QA_PROVIDER", "")
		t.Setenv("SHMEM_LLM_PROVIDER", "")
		t.Setenv("SHMEM_PROVIDER", "openai")
		if v, _ := FirstEnv("SHMEM_QA_PROVIDER", "SHMEM_PROVIDER", "SHMEM_LLM_PROVIDER"); v != "openai" {
			t.Errorf("QA: got %q, want openai", v)
		}
		if v, _ := FirstEnv("SHMEM_LLM_PROVIDER", "SHMEM_PROVIDER"); v != "openai" {
			t.Errorf("routing: got %q, want openai", v)
		}
	})

	// The long-standing behaviour: someone who set only SHMEM_LLM_PROVIDER
	// gets it for QA too. Adding SHMEM_PROVIDER must not disturb that.
	t.Run("legacy QA fallback to SHMEM_LLM_PROVIDER survives", func(t *testing.T) {
		t.Setenv("SHMEM_QA_PROVIDER", "")
		t.Setenv("SHMEM_PROVIDER", "")
		t.Setenv("SHMEM_LLM_PROVIDER", "ollama")
		v, from := FirstEnv("SHMEM_QA_PROVIDER", "SHMEM_PROVIDER", "SHMEM_LLM_PROVIDER")
		if v != "ollama" || from != "SHMEM_LLM_PROVIDER" {
			t.Errorf("got %q from %q, want ollama from SHMEM_LLM_PROVIDER", v, from)
		}
	})

	t.Run("nothing set reports the primary name", func(t *testing.T) {
		t.Setenv("SHMEM_QA_PROVIDER", "")
		t.Setenv("SHMEM_PROVIDER", "")
		t.Setenv("SHMEM_LLM_PROVIDER", "")
		if v, from := FirstEnv("SHMEM_QA_PROVIDER", "SHMEM_PROVIDER"); v != "" || from != "SHMEM_QA_PROVIDER" {
			t.Errorf("got %q from %q, want empty from SHMEM_QA_PROVIDER", v, from)
		}
	})
}
