package llm

import "testing"

func TestSweepModelInheritsQA(t *testing.T) {
	for _, k := range append(append([]string{}, SweepProviderChain...), SweepModelChain...) {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("SHMEM_QA_MODEL", "claude-sonnet-4-6")

	if m, _ := SweepModel(); m != "claude-sonnet-4-6" {
		t.Errorf("unset: sweep model = %q; want the QA model", m)
	}
	t.Setenv("SHMEM_SWEEP_MODEL", "claude-haiku-4-5-20251001")
	if m, from := SweepModel(); m != "claude-haiku-4-5-20251001" || from != "SHMEM_SWEEP_MODEL" {
		t.Errorf("SHMEM_SWEEP_MODEL: sweep model = %q from %s", m, from)
	}
	t.Setenv("SHMEM_SWEEP_MODEL", "")

	// Same provider as QA: the QA model still applies.
	t.Setenv("SHMEM_SWEEP_PROVIDER", "anthropic")
	if m, _ := SweepModel(); m != "claude-sonnet-4-6" {
		t.Errorf("same provider: sweep model = %q; want the QA model", m)
	}
	// Another provider: not the QA provider's model, that provider's default.
	t.Setenv("SHMEM_SWEEP_PROVIDER", "openai")
	if m, _ := SweepModel(); m != "" {
		t.Errorf("other provider: sweep model = %q; want the provider default", m)
	}
	if p, from := FirstEnv(SweepProviderChain...); p != "openai" || from != "SHMEM_SWEEP_PROVIDER" {
		t.Errorf("sweep provider = %q from %s", p, from)
	}
}

func TestSweepModelMatchesAnAutoDetectedQAProvider(t *testing.T) {
	for _, k := range append(append([]string{}, SweepProviderChain...), SweepModelChain...) {
		t.Setenv(k, "")
	}
	for _, k := range []string{"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY", "GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY", "SHMEM_ANTHROPIC_KEY"} {
		t.Setenv(k, "")
	}
	t.Setenv("ANTHROPIC_API_KEY", "test")
	t.Setenv("SHMEM_QA_MODEL", "claude-sonnet-4-6")
	t.Setenv("SHMEM_SWEEP_PROVIDER", "anthropic")
	if m, _ := SweepModel(); m != "claude-sonnet-4-6" {
		t.Errorf("sweep model = %q; the auto-detected QA provider matches, so the QA model applies", m)
	}
}
