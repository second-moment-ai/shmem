package llm

import "testing"

func TestScanModelInheritsQA(t *testing.T) {
	for _, k := range append(append([]string{}, ScanProviderChain...), ScanModelChain...) {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("SHMEM_QA_MODEL", "claude-sonnet-4-6")

	if m, _ := ScanModel(); m != "claude-sonnet-4-6" {
		t.Errorf("unset: scan model = %q; want the QA model", m)
	}
	t.Setenv("SHMEM_SCAN_MODEL", "claude-haiku-4-5-20251001")
	if m, from := ScanModel(); m != "claude-haiku-4-5-20251001" || from != "SHMEM_SCAN_MODEL" {
		t.Errorf("SHMEM_SCAN_MODEL: scan model = %q from %s", m, from)
	}
	t.Setenv("SHMEM_SCAN_MODEL", "")

	// Same provider as QA: the QA model still applies.
	t.Setenv("SHMEM_SCAN_PROVIDER", "anthropic")
	if m, _ := ScanModel(); m != "claude-sonnet-4-6" {
		t.Errorf("same provider: scan model = %q; want the QA model", m)
	}
	// Another provider: not the QA provider's model, that provider's default.
	t.Setenv("SHMEM_SCAN_PROVIDER", "openai")
	if m, _ := ScanModel(); m != "" {
		t.Errorf("other provider: scan model = %q; want the provider default", m)
	}
	if p, from := FirstEnv(ScanProviderChain...); p != "openai" || from != "SHMEM_SCAN_PROVIDER" {
		t.Errorf("scan provider = %q from %s", p, from)
	}
}

func TestScanModelMatchesAnAutoDetectedQAProvider(t *testing.T) {
	for _, k := range append(append([]string{}, ScanProviderChain...), ScanModelChain...) {
		t.Setenv(k, "")
	}
	for _, k := range []string{"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY", "GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY", "SHMEM_ANTHROPIC_KEY"} {
		t.Setenv(k, "")
	}
	t.Setenv("ANTHROPIC_API_KEY", "test")
	t.Setenv("SHMEM_QA_MODEL", "claude-sonnet-4-6")
	t.Setenv("SHMEM_SCAN_PROVIDER", "anthropic")
	if m, _ := ScanModel(); m != "claude-sonnet-4-6" {
		t.Errorf("scan model = %q; the auto-detected QA provider matches, so the QA model applies", m)
	}
}
