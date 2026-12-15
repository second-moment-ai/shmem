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

// The status line is opt-in: a plain install leaves the slot empty.
func TestInstall_StatusLineOffByDefault(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock", noPrompt: true})
	if sl := statusLineOf(t, claudeDir); sl != nil {
		t.Fatalf("plain install set the status line: %v", sl)
	}
	if strings.Contains(out, "status line") {
		t.Errorf("plain install talked about the status line:\n%s", out)
	}
	if got := statusLineStatus(); !strings.HasPrefix(got, "off") {
		t.Errorf("admin status row = %q", got)
	}
}

func TestInstall_StatusLineOptIn(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	opts := installOpts{noImport: true, provider: "mock", noPrompt: true}
	on := opts
	on.statusline = "on"

	out := runInstallCaptured(t, on)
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

	// A later plain install keeps it, quietly.
	out = runInstallCaptured(t, opts)
	if strings.Contains(out, "status line") {
		t.Errorf("second install talked about the status line:\n%s", out)
	}
	if !isShmemStatusLine(statusLineOf(t, claudeDir)) {
		t.Error("a plain install dropped the status line")
	}

	// --no-statusline removes it, and a later plain install doesn't add
	// it back, under this data root or another.
	off := opts
	off.statusline = "off"
	out = runInstallCaptured(t, off)
	if statusLineOf(t, claudeDir) != nil {
		t.Fatal("--no-statusline left it in place")
	}
	if !strings.Contains(out, "removed shmem's status line") {
		t.Errorf("no confirmation:\n%s", out)
	}
	runInstallCaptured(t, opts)
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "other-root"))
	runInstallCaptured(t, opts)
	if statusLineOf(t, claudeDir) != nil {
		t.Error("a later install re-added it")
	}
}

func TestInstall_StatusLineLeavesTheUsersOwn(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	own := `{"statusLine":{"type":"command","command":"~/bin/my-line.sh","padding":1}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", "on", "off"} {
		out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock", noPrompt: true, statusline: mode})
		sl, _ := statusLineOf(t, claudeDir).(map[string]any)
		if sl["command"] != "~/bin/my-line.sh" || sl["padding"] != float64(1) {
			t.Fatalf("mode %q changed the user's status line: %v", mode, sl)
		}
		if snip := strings.Contains(out, `{"statusLine":{"command":"shmem statusline --root `); snip != (mode == "on") {
			t.Errorf("mode %q: snippet printed = %v:\n%s", mode, snip, out)
		}
	}
	if got := statusLineStatus(); !strings.Contains(got, "its own") {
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
