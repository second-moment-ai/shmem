package cli

import (
	"os"
	"strings"
	"testing"
)

// The routing row of `config show` must mirror the runtime's provider
// resolution: with no SHMEM_LLM_PROVIDER but an API key in env, the
// runtime auto-detects the key's provider, and the display must say so
// instead of claiming the literal ollama default.
func TestCaptureConfig_RoutingMirrorsAutoDetect(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_NO_MODEL_PROBE", "1")
	for _, k := range []string{"SHMEM_LLM_PROVIDER", "SHMEM_QA_PROVIDER"} {
		os.Unsetenv(k)
	}
	t.Setenv("OPENAI_API_KEY", "sk-test")

	snap := captureConfig()
	if len(snap.Routing) == 0 {
		t.Fatal("no routing rows")
	}
	if snap.Routing[0].Value != "openai" {
		t.Errorf("routing provider = %q (source %q), want auto-detected openai",
			snap.Routing[0].Value, snap.Routing[0].Source)
	}
}

// `config show` reports the log retention with where it came from: the
// default when unset, the setting when valid, the default (flagged) when
// not.
func TestCaptureConfig_LogRetention(t *testing.T) {
	envSandbox(t)
	for _, c := range []struct{ set, value, source string }{
		{"", "365d", "default"},
		{"90d", "90d", "shell env"},
		{"forever", "forever", "shell env"},
		{"soon", "365d", "invalid"},
	} {
		t.Setenv("SHMEM_LOG_RETENTION", c.set)
		got := logsConfig()[0]
		if got.Key != "retention" || got.Value != c.value || !strings.Contains(got.Source, c.source) {
			t.Errorf("SHMEM_LOG_RETENTION=%q: %+v, want %s from %s", c.set, got, c.value, c.source)
		}
	}
}
