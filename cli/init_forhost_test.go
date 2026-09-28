package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// normalizeHost maps user-supplied --for values onto canonical host
// names. Both the full forms (the canonical surface) and the short
// aliases (what users naturally type) must round-trip to the right
// canonical name; anything else is an error.
func TestNormalizeHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  bool
	}{
		{"", "claude-code", false},
		{"claude-code", "claude-code", false},
		{"claude", "claude-code", false},
		{"CLAUDE-CODE", "claude-code", false},
		{"  claude  ", "claude-code", false},
		{"codex-cli", "codex-cli", false},
		{"codex", "codex-cli", false},
		{"gemini-cli", "gemini-cli", false},
		{"gemini", "gemini-cli", false},
		{"openai-codex", "", true},
		{"bard", "", true},
	}
	for _, c := range cases {
		got, err := normalizeHost(c.in)
		if c.err {
			if err == nil {
				t.Errorf("normalizeHost(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeHost(%q) errored: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("normalizeHost(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// `shmem init --for codex-cli` (no --global) is project-scoped: it
// writes the project marker, drops ./AGENTS.md with the memory section,
// and idempotently ensures user-level hooks live at ~/.codex/hooks.json.
func TestRunInitCodexProject_WritesProjectArtifacts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)

	if err := runInitCodexProject(false); err != nil {
		t.Fatalf("runInitCodexProject: %v", err)
	}

	// Project marker
	if _, err := os.Stat(filepath.Join(cwd, ".shmem", "project")); err != nil {
		t.Errorf(".shmem/project marker not written: %v", err)
	}
	// Project AGENTS.md with the memory section
	data, err := os.ReadFile(filepath.Join(cwd, "AGENTS.md"))
	if err != nil {
		t.Fatalf("./AGENTS.md not written: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "## Memory (shmem)") {
		t.Errorf("./AGENTS.md missing memory section:\n%s", got)
	}
	if !strings.Contains(got, "shmem ask") {
		t.Errorf("./AGENTS.md should reference shmem ask (CLI mode):\n%s", got)
	}

	// User-level hooks wired
	hooksData, err := os.ReadFile(filepath.Join(home, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("~/.codex/hooks.json not written: %v", err)
	}
	if !strings.Contains(string(hooksData), "shmem hook") {
		t.Errorf("~/.codex/hooks.json missing shmem entries:\n%s", hooksData)
	}
}

// The project flow must not also write the user-level AGENTS.md —
// content would just be a duplicate of the project AGENTS.md that
// Codex already merges with the project one. Keep them distinct
// concerns: project flow = project artifacts; --global flow = user
// artifacts. (Idempotent re-runs across multiple projects shouldn't
// pile state into ~/.codex/.)
func TestRunInitCodexProject_DoesNotWriteUserLevelAgentsMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)

	if err := runInitCodexProject(false); err != nil {
		t.Fatalf("runInitCodexProject: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "AGENTS.md")); err == nil {
		t.Errorf("project flow should not write ~/.codex/AGENTS.md")
	}
}

// Running `--for codex-cli` in two different cwds wires hooks once
// (idempotent at the user level) and writes one AGENTS.md per project.
func TestRunInitCodexProject_IdempotentAcrossProjects(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	projA := t.TempDir()
	projB := t.TempDir()

	t.Chdir(projA)
	if err := runInitCodexProject(false); err != nil {
		t.Fatalf("project A: %v", err)
	}
	t.Chdir(projB)
	if err := runInitCodexProject(false); err != nil {
		t.Fatalf("project B: %v", err)
	}

	if _, err := os.Stat(filepath.Join(projA, "AGENTS.md")); err != nil {
		t.Errorf("project A AGENTS.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projB, "AGENTS.md")); err != nil {
		t.Errorf("project B AGENTS.md missing: %v", err)
	}
	hooks, err := os.ReadFile(filepath.Join(home, ".codex", "hooks.json"))
	if err != nil {
		t.Fatalf("hooks: %v", err)
	}
	if c := strings.Count(string(hooks), "shmem hook user-message"); c != 1 {
		t.Errorf("user-message hook appears %d times after 2 project inits, want 1", c)
	}
}

// Same shape for `shmem init --for gemini-cli` (project-scoped).
func TestRunInitGeminiProject_WritesProjectArtifacts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)

	if err := runInitGeminiProject(false); err != nil {
		t.Fatalf("runInitGeminiProject: %v", err)
	}

	if _, err := os.Stat(filepath.Join(cwd, ".shmem", "project")); err != nil {
		t.Errorf(".shmem/project marker not written: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cwd, "GEMINI.md"))
	if err != nil {
		t.Fatalf("./GEMINI.md not written: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "## Memory (shmem)") {
		t.Errorf("./GEMINI.md missing memory section:\n%s", got)
	}
	if !strings.Contains(got, "shmem ask") {
		t.Errorf("./GEMINI.md should reference shmem ask (CLI mode):\n%s", got)
	}
	settingsData, err := os.ReadFile(filepath.Join(home, ".gemini", "settings.json"))
	if err != nil {
		t.Fatalf("~/.gemini/settings.json not written: %v", err)
	}
	if !strings.Contains(string(settingsData), "shmem hook") {
		t.Errorf("~/.gemini/settings.json missing shmem entries:\n%s", settingsData)
	}
}

func TestRunInitGeminiProject_DoesNotWriteUserLevelGeminiMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := t.TempDir()
	t.Chdir(cwd)

	if err := runInitGeminiProject(false); err != nil {
		t.Fatalf("runInitGeminiProject: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "GEMINI.md")); err == nil {
		t.Errorf("project flow should not write ~/.gemini/GEMINI.md")
	}
}
