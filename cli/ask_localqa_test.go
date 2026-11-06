package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

func TestNoteLocalQA_OncePerInterval(t *testing.T) {
	if err := os.MkdirAll(envSandbox(t), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
	now := time.Now()

	var out bytes.Buffer
	noteLocalQA(&out, now)
	if !strings.Contains(out.String(), llm.LocalQANote) {
		t.Fatalf("first ask on a local model should carry the note; got %q", out.String())
	}

	out.Reset()
	noteLocalQA(&out, now.Add(time.Hour))
	if out.Len() != 0 {
		t.Errorf("the note should not repeat within a day; got %q", out.String())
	}

	noteLocalQA(&out, now.Add(localQANoteInterval+time.Minute))
	if !strings.Contains(out.String(), llm.LocalQANote) {
		t.Errorf("the note should come back after a day; got %q", out.String())
	}
}

func TestGetQALLM_NotesLocalFallback(t *testing.T) {
	if err := os.MkdirAll(envSandbox(t), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_QA_PROVIDER", "openai") // no key, so it fails to build

	out := captureStderr(t, func() { getQALLM(llm.NewOllamaLLM("qwen2.5:1.5b", "http://127.0.0.1:1")) })
	if !strings.Contains(out, llm.LocalQANote) {
		t.Errorf("a cloud provider that falls back to a local model should get the note; got %q", out)
	}
}

func TestGetQALLM_SilentForCloudProviders(t *testing.T) {
	if err := os.MkdirAll(envSandbox(t), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")

	out := captureStderr(t, func() { getQALLM(llm.NewMockLLM()) })
	if strings.Contains(out, llm.LocalQANote) {
		t.Errorf("a cloud provider gets no note; got %q", out)
	}
}

func TestResolveQAProviderModel_OpenRouterKeyOnly(t *testing.T) {
	envSandbox(t)
	for _, k := range []string{"SHMEM_PROVIDER", "SHMEM_LLM_PROVIDER"} {
		t.Setenv(k, "")
	}
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")

	if p, _ := resolveQAProviderModel(); p != "openrouter" {
		t.Errorf("an OpenRouter key alone should resolve to openrouter, got %q", p)
	}
	if got := checkQAProvider("openrouter"); got != "API key configured" {
		t.Errorf("checkQAProvider(openrouter) = %q", got)
	}
}
