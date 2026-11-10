package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With no LLM and no agent wired, status says both plainly instead of
// naming the Ollama default and a bare "not configured".
func TestStatus_NoLLMNoAgent(t *testing.T) {
	installSandbox(t)
	t.Setenv("GEMINI_CLI_HOME", "")
	t.Chdir(t.TempDir())

	out := captureStdout(t, func() {
		if err := runStatus("v0.0.0-test", false); err != nil {
			t.Errorf("runStatus: %v", err)
		}
	})
	for _, want := range []string{"QA LLM:  none found", "needs an LLM", "Setup: no agent connected", "shmem install"} {
		if !strings.Contains(out, want) {
			t.Errorf("status missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ollama") && strings.Contains(out, "UNVERIFIED") {
		t.Errorf("status should not report the Ollama default when nothing is configured:\n%s", out)
	}
}

// Every agent install wires is reported, not just Claude Code.
func TestStatus_ListsConnectedAgents(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("GEMINI_CLI_HOME", "")
	t.Chdir(t.TempDir())
	for _, bin := range []string{"codex", "gemini", "opencode"} {
		if err := os.WriteFile(filepath.Join(binDir, bin), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})

	out := captureStdout(t, func() {
		if err := runStatus("v0.0.0-test", false); err != nil {
			t.Errorf("runStatus: %v", err)
		}
	})
	if !strings.Contains(out, "Setup: OK — capturing from Claude Code (hooks and MCP server), Codex, Gemini CLI, OpenCode") {
		t.Errorf("status should list every wired agent:\n%s", out)
	}
}
