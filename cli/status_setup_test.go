package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if !strings.Contains(out, "Setup: OK — capturing from Claude Code, Codex, Gemini CLI, OpenCode") {
		t.Errorf("status should list every wired agent:\n%s", out)
	}
}

// Last is shown in local time, as the "ago" beside it implies, and the
// usage line says what it counts: weeks with an ask or search, which a
// fresh store has none of even with facts in it.
func TestStatus_LastInLocalTimeAndUsage(t *testing.T) {
	installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Chdir(t.TempDir())
	orig := time.Local
	t.Cleanup(func() { time.Local = orig })

	// Stored in UTC, as imported transcripts are; read back at UTC-4.
	time.Local = time.UTC
	add := newAddCmd()
	add.SetArgs([]string{"a fact"})
	captureStdout(t, func() {
		if err := add.Execute(); err != nil {
			t.Errorf("add: %v", err)
		}
	})
	time.Local = time.FixedZone("UTC-4", -4*60*60)
	before := time.Now().In(time.Local).Format("2006-01-02 15:04")
	out := captureStdout(t, func() {
		if err := runStatus("v0.0.0-test", false); err != nil {
			t.Errorf("runStatus: %v", err)
		}
	})
	after := time.Now().In(time.Local).Format("2006-01-02 15:04")
	if !strings.Contains(out, "Last:    "+before) && !strings.Contains(out, "Last:    "+after) {
		t.Errorf("want Last in local time (%s); got:\n%s", before, out)
	}
	if !strings.Contains(out, "Used:    no asks or searches in the last 4 weeks") {
		t.Errorf("want the usage line for a store never read; got:\n%s", out)
	}
}
