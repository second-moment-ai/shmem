package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeHookSettings(t *testing.T, path string, eventCommands map[string]string) {
	t.Helper()
	hooks := make(map[string]any)
	for event, cmd := range eventCommands {
		hooks[event] = []any{
			map[string]any{
				"hooks": []any{
					map[string]any{"type": "command", "command": cmd, "timeout": 10},
				},
			},
		}
	}
	data, err := json.MarshalIndent(map[string]any{"hooks": hooks}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// setArgs replaces os.Args for the duration of the test.
func setArgs(t *testing.T, args ...string) {
	t.Helper()
	old := os.Args
	os.Args = args
	t.Cleanup(func() { os.Args = old })
}

func TestNormalizeHookCommand(t *testing.T) {
	cases := []struct {
		in   []string
		want []string // nil means "not a shmem hook command"
	}{
		{[]string{"shmem", "hook", "tool-use"}, []string{"shmem", "hook", "tool-use"}},
		{[]string{"/usr/local/bin/shmem", "hook", "response", "--caller-agent", "x"},
			[]string{"shmem", "hook", "response", "--caller-agent", "x"}},
		{[]string{"shmem", "ask", "hi"}, nil},
		{[]string{"rm", "hook", "tool-use"}, nil},
		{[]string{"shmem"}, nil},
	}
	for _, c := range cases {
		got := normalizeHookCommand(c.in)
		if (got == nil) != (c.want == nil) || !hookCommandsEqual(got, c.want) && c.want != nil {
			t.Errorf("normalizeHookCommand(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestDeferToMoreSpecificHook(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_PROJECT_DIR", proj)

	userSettings := filepath.Join(home, ".claude", "settings.json")
	projSettings := filepath.Join(proj, ".claude", "settings.json")

	// Global registers with a flag, project registers without — Dan's-machine
	// shape. The global invocation must defer, the project one must run.
	writeHookSettings(t, userSettings, map[string]string{
		"PostToolUse": "shmem hook tool-use --caller-agent claude-code",
	})
	writeHookSettings(t, projSettings, map[string]string{
		"PostToolUse": "shmem hook tool-use",
	})

	setArgs(t, "/opt/bin/shmem", "hook", "tool-use", "--caller-agent", "claude-code")
	if !deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("global-shaped invocation should defer to project registration")
	}

	setArgs(t, "shmem", "hook", "tool-use")
	if deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("project-shaped invocation must not defer")
	}

	// Identical commands at both levels: nobody defers (marker layer handles it).
	writeHookSettings(t, projSettings, map[string]string{
		"PostToolUse": "shmem hook tool-use --caller-agent claude-code",
	})
	setArgs(t, "shmem", "hook", "tool-use", "--caller-agent", "claude-code")
	if deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("invocation matching the most specific registration must not defer")
	}

	// Invocation matching nothing we can see: fail open, never defer.
	setArgs(t, "shmem", "hook", "tool-use", "--caller-agent", "cursor")
	if deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("unrecognized invocation must fail open")
	}

	// No project registration at all: global runs.
	os.Remove(projSettings)
	setArgs(t, "shmem", "hook", "tool-use", "--caller-agent", "claude-code")
	if deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("sole global registration must not defer")
	}
}

func TestDeferFallsBackToCwdWithoutProjectDirEnv(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_PROJECT_DIR", "")

	writeHookSettings(t, filepath.Join(home, ".claude", "settings.json"), map[string]string{
		"Stop": "shmem hook response --caller-agent claude-code",
	})
	writeHookSettings(t, filepath.Join(proj, ".claude", "settings.json"), map[string]string{
		"Stop": "shmem hook response",
	})

	setArgs(t, "shmem", "hook", "response", "--caller-agent", "claude-code")
	if !deferToMoreSpecificHook("Stop", proj) {
		t.Error("cwd at the project root should find project settings and defer")
	}

	// A NESTED cwd must NOT defer: Claude Code loads project settings from
	// the launch directory only, so the parent registration never fired for
	// this session — the global invocation is the only capture there is.
	nested := filepath.Join(proj, "a", "b")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if deferToMoreSpecificHook("Stop", nested) {
		t.Error("nested cwd must not defer to parent settings that never fired")
	}
}

func TestSettingsLocalIsMostSpecific(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_PROJECT_DIR", proj)

	writeHookSettings(t, filepath.Join(proj, ".claude", "settings.json"), map[string]string{
		"PostToolUse": "shmem hook tool-use",
	})
	writeHookSettings(t, filepath.Join(proj, ".claude", "settings.local.json"), map[string]string{
		"PostToolUse": "shmem hook tool-use --caller-agent local-override",
	})

	setArgs(t, "shmem", "hook", "tool-use")
	if !deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("settings.json invocation should defer to settings.local.json")
	}
	setArgs(t, "shmem", "hook", "tool-use", "--caller-agent", "local-override")
	if deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("settings.local.json invocation must not defer")
	}
}

func TestClaimHookEvent(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())

	if !claimHookEvent("PostToolUse", "session-1\x00tool-use-1") {
		t.Fatal("first claim must succeed")
	}
	if claimHookEvent("PostToolUse", "session-1\x00tool-use-1") {
		t.Error("second claim of the same event must fail")
	}
	if !claimHookEvent("PostToolUse", "session-1\x00tool-use-2") {
		t.Error("different event key must claim independently")
	}
	if !claimHookEvent("Stop", "session-1\x00tool-use-1") {
		t.Error("same seed under a different event must claim independently")
	}
}

func TestClaimHookEventStealsStaleMarker(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	if !claimHookEvent("Stop", "old-event") {
		t.Fatal("first claim must succeed")
	}

	// Age every marker past the TTL, then the same key must claim again.
	dir := filepath.Join(root, "hook-dedup")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected marker files in %s: %v", dir, err)
	}
	old := time.Now().Add(-2 * hookDedupTTL)
	for _, e := range entries {
		if err := os.Chtimes(filepath.Join(dir, e.Name()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if !claimHookEvent("Stop", "old-event") {
		t.Error("stale marker must be stolen and re-claimed")
	}
}

func TestShouldSkipHookEventDisableEnv(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_HOOK_DEDUP", "off")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_PROJECT_DIR", "")

	// Even repeated identical events capture when dedup is disabled.
	if shouldSkipHookEvent("Stop", t.TempDir(), "seed") {
		t.Error("dedup disabled: must not skip")
	}
	if shouldSkipHookEvent("Stop", t.TempDir(), "seed") {
		t.Error("dedup disabled: must not skip on repeat")
	}
}

// A --root that needed quoting compares by its shell-split value, so the
// global registration still defers to a more specific one.
func TestDeferToMoreSpecificHook_QuotedRoot(t *testing.T) {
	home := t.TempDir()
	proj := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_PROJECT_DIR", proj)
	root := "/Users/a b/.shmem"
	writeHookSettings(t, filepath.Join(home, ".claude", "settings.json"), map[string]string{
		"PostToolUse": "shmem hook tool-use --caller-agent claude-code --root " + shellQuote(root),
	})
	writeHookSettings(t, filepath.Join(proj, ".claude", "settings.json"), map[string]string{
		"PostToolUse": "shmem hook tool-use",
	})
	setArgs(t, "shmem", "hook", "tool-use", "--caller-agent", "claude-code", "--root", root)
	if !deferToMoreSpecificHook("PostToolUse", proj) {
		t.Error("global invocation with a quoted --root should defer to the project registration")
	}
}
