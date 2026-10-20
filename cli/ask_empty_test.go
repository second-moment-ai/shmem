package cli

import (
	"strings"
	"testing"
)

// An empty store answers "No memories found." With no LLM set up, the
// setup note follows, so a first ask on a new machine says how to make
// answers work; with one, the note stays out of the way.
func TestAskEmptyStoreSetupNote(t *testing.T) {
	installSandbox(t)

	run := func() string {
		t.Helper()
		return captureStderr(t, func() {
			cmd := newAskCmd()
			cmd.SetArgs([]string{"what did I work on?"})
			if err := cmd.Execute(); err != nil {
				t.Errorf("ask on an empty store should not fail: %v", err)
			}
		})
	}

	out := run()
	if !strings.Contains(out, "No memories found.") {
		t.Errorf("want the empty-store message; got:\n%s", out)
	}
	if !strings.Contains(out, "shmem install") {
		t.Errorf("with no LLM, want the setup note; got:\n%s", out)
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	out = run()
	if !strings.Contains(out, "No memories found.") || strings.Contains(out, "shmem install") {
		t.Errorf("with an LLM, want only the empty-store message; got:\n%s", out)
	}
}
