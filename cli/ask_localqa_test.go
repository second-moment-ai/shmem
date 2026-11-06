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

func TestNoteLocalQA_SilentForCloudProviders(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_QA_PROVIDER", "anthropic")

	var out bytes.Buffer
	noteLocalQA(&out, time.Now())
	if out.Len() != 0 {
		t.Errorf("a cloud provider gets no note; got %q", out.String())
	}
}
