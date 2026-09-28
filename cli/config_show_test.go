package cli

import (
	"os"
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
