package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	if !strings.Contains(out, "needs an LLM") {
		t.Errorf("with no LLM, want the setup note; got:\n%s", out)
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	out = run()
	if !strings.Contains(out, "No memories found.") || strings.Contains(out, "needs an LLM") {
		t.Errorf("with an LLM, want only the empty-store message; got:\n%s", out)
	}
}

// An LLM set up after install, here a Claude Code sign-in, is found the
// next time ask runs and saved, so install doesn't have to run again.
func TestAskAdoptsLLMSetUpSinceInstall(t *testing.T) {
	root, _, binDir := installSandbox(t)
	fake := "#!/bin/sh\nif [ \"$1\" = auth ]; then echo '{\"loggedIn\": true}'; fi\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}

	out := captureStderr(t, func() {
		cmd := newAskCmd()
		cmd.SetArgs([]string{"what did I work on?"})
		if err := cmd.Execute(); err != nil {
			t.Errorf("ask: %v", err)
		}
	})
	if !strings.Contains(out, "Answering through your Claude Code sign-in") {
		t.Errorf("ask should say what it found; got:\n%s", out)
	}
	if strings.Contains(out, "needs an LLM") {
		t.Errorf("with an LLM found, the setup note shouldn't show; got:\n%s", out)
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(env), "SHMEM_QA_PROVIDER=claude-cli") {
		t.Errorf(".env should record the provider it found; got:\n%s", env)
	}
}

// --json on an empty store still prints a JSON document; the hints stay
// on stderr.
func TestAskEmptyStoreJSON(t *testing.T) {
	installSandbox(t)
	var stderr string
	stdout := captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			cmd := newAskCmd()
			cmd.SetArgs([]string{"--json", "what did I work on?"})
			if err := cmd.Execute(); err != nil {
				t.Errorf("ask --json on an empty store should not fail: %v", err)
			}
		})
	})
	var got struct {
		Answer         string `json:"answer"`
		FactsConsulted *int   `json:"facts_consulted"`
		Citations      []any  `json:"citations"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%q", err, stdout)
	}
	if got.Answer != "No memories found." || got.FactsConsulted == nil || *got.FactsConsulted != 0 || got.Citations == nil {
		t.Errorf("json = %s", stdout)
	}
	if !strings.Contains(stderr, "No memories found.") {
		t.Errorf("the hint should stay on stderr; got:\n%s", stderr)
	}
}
