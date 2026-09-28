package warn

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestWarnf_BasicEmission(t *testing.T) {
	Reset()
	var buf bytes.Buffer
	SetOutput(&buf)
	defer SetOutput(os.Stderr)

	Warnf("provider", "no SHMEM_QA_PROVIDER set; defaulting to %s", "ollama")

	got := buf.String()
	if !strings.HasPrefix(got, "shmem: warning [provider]: ") {
		t.Errorf("missing prefix in output: %q", got)
	}
	if !strings.Contains(got, "defaulting to ollama") {
		t.Errorf("missing formatted message in output: %q", got)
	}
}

func TestWarnf_DedupesByCategoryAndMessage(t *testing.T) {
	Reset()
	var buf bytes.Buffer
	SetOutput(&buf)
	defer SetOutput(os.Stderr)

	Warnf("retrieval", "trimmed 7 facts to fit budget")
	Warnf("retrieval", "trimmed 7 facts to fit budget")
	Warnf("retrieval", "trimmed 7 facts to fit budget")

	if got := strings.Count(buf.String(), "\n"); got != 1 {
		t.Errorf("expected 1 line, got %d:\n%s", got, buf.String())
	}
}

func TestWarnf_DifferentMessagesNotDeduped(t *testing.T) {
	Reset()
	var buf bytes.Buffer
	SetOutput(&buf)
	defer SetOutput(os.Stderr)

	Warnf("retrieval", "trimmed 7 facts")
	Warnf("retrieval", "trimmed 9 facts")

	if got := strings.Count(buf.String(), "\n"); got != 2 {
		t.Errorf("expected 2 lines, got %d:\n%s", got, buf.String())
	}
}

func TestWarnf_QuietEnvSuppressesOutput(t *testing.T) {
	Reset()
	var buf bytes.Buffer
	SetOutput(&buf)
	defer SetOutput(os.Stderr)

	t.Setenv("SHMEM_QUIET", "1")
	Warnf("provider", "should not appear")

	if buf.Len() != 0 {
		t.Errorf("expected no output with SHMEM_QUIET=1, got: %q", buf.String())
	}
}
