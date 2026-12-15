package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func statusLineOf(t *testing.T, claudeDir string) any {
	t.Helper()
	var s map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(claudeDir, "settings.json"))), &s); err != nil {
		t.Fatal(err)
	}
	return s["statusLine"]
}

func TestInstall_StatusLineAddedWhenEmpty(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	t.Setenv(statusLineOffEnv, "")
	os.Unsetenv(statusLineOffEnv)
	opts := installOpts{noImport: true, provider: "mock", noPrompt: true}

	out := runInstallCaptured(t, opts)
	sl, _ := statusLineOf(t, claudeDir).(map[string]any)
	if sl["type"] != "command" || !strings.HasSuffix(sl["command"].(string), statusLineCommand("shmem")) {
		t.Fatalf("statusLine = %v", sl)
	}
	if !strings.Contains(out, "status line shows this session's memory") {
		t.Errorf("no confirmation:\n%s", out)
	}
	if got := statusLineStatus(); got != "shmem (Claude Code)" {
		t.Errorf("admin status row = %q", got)
	}

	// Re-running keeps it, quietly.
	out = runInstallCaptured(t, opts)
	if strings.Contains(out, "status line") {
		t.Errorf("second install talked about the status line:\n%s", out)
	}
	if !isShmemStatusLine(statusLineOf(t, claudeDir)) {
		t.Error("second install lost the status line")
	}
}

func TestInstall_StatusLineLeavesTheUsersOwn(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	os.Unsetenv(statusLineOffEnv)
	own := `{"statusLine":{"type":"command","command":"~/bin/my-line.sh","padding":1}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock", noPrompt: true})
	sl, _ := statusLineOf(t, claudeDir).(map[string]any)
	if sl["command"] != "~/bin/my-line.sh" || sl["padding"] != float64(1) {
		t.Fatalf("user's status line changed: %v", sl)
	}
	if !strings.Contains(out, `{"statusLine":{"command":"shmem statusline --root `) {
		t.Errorf("no snippet:\n%s", out)
	}
	if got := statusLineStatus(); !strings.Contains(got, "its own") {
		t.Errorf("admin status row = %q", got)
	}
}

func TestInstall_NoStatusLineRemovesAndSticks(t *testing.T) {
	root, claudeDir, _ := installSandbox(t)
	os.Unsetenv(statusLineOffEnv)
	opts := installOpts{noImport: true, provider: "mock", noPrompt: true}
	runInstallCaptured(t, opts)
	if !isShmemStatusLine(statusLineOf(t, claudeDir)) {
		t.Fatal("not added")
	}

	off := opts
	off.noStatusline = true
	out := runInstallCaptured(t, off)
	if statusLineOf(t, claudeDir) != nil {
		t.Fatal("--no-statusline left it in place")
	}
	if !strings.Contains(out, "removed shmem's status line") {
		t.Errorf("no confirmation:\n%s", out)
	}
	if env := readFile(t, filepath.Join(root, ".env")); !strings.Contains(env, "SHMEM_STATUSLINE=off") {
		t.Errorf("not recorded in .env:\n%s", env)
	}

	runInstallCaptured(t, opts)
	if statusLineOf(t, claudeDir) != nil {
		t.Error("a later install re-added it")
	}
	if got := statusLineStatus(); got != "off (SHMEM_STATUSLINE=off)" {
		t.Errorf("admin status row = %q", got)
	}
}

func TestIsShmemStatusLine(t *testing.T) {
	for cmd, want := range map[string]bool{
		"shmem statusline":                                true,
		"/usr/local/bin/shmem statusline":                 true,
		`"/home/a b/bin/shmem" statusline`:                true,
		"/home/user/Application Support/shmem statusline": true,
		"shmem stats":                                     false,
		"my-line.sh":                                      false,
		"notshmem statusline":                             false,
		"shmem statusline --root /data/shmem":             true,
		"shmem statusline --root '/a b/shmem'":            true,
		"shmem statusline --verbose":                      false,
	} {
		if got := isShmemStatusLine(map[string]any{"type": "command", "command": cmd}); got != want {
			t.Errorf("%q: got %v", cmd, got)
		}
	}
	if isShmemStatusLine("shmem statusline") {
		t.Error("a bare string counted as ours")
	}
}

// A custom data root goes into the command as --root, which the fast
// path accepts; the default root adds nothing.
func TestStatusLineCommandRoot(t *testing.T) {
	home, _ := os.UserHomeDir()
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))
	if got := statusLineCommand("shmem"); got != "shmem statusline" {
		t.Errorf("default root: %q", got)
	}
	t.Setenv("SHMEM_ROOT", "/data/my shmem")
	got := statusLineCommand("shmem")
	if got != "shmem statusline --root '/data/my shmem'" {
		t.Errorf("custom root: %q", got)
	}
	if !isShmemStatusLine(map[string]any{"type": "command", "command": got}) {
		t.Errorf("%q not recognised as ours", got)
	}
	for args, want := range map[string]bool{
		"": true, "--root /d": true, "--root=/d": true, "--help": false, "--root": false, "--root /d x": false,
	} {
		if got := StatuslineFastArgs(strings.Fields(args)); got != want {
			t.Errorf("StatuslineFastArgs(%q) = %v, want %v", args, got, want)
		}
	}
}
