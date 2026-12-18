package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// legacyProjectSettings is a project .claude/settings.json as an older
// shmem init left it, with the user's own settings around shmem's
// hooks: a permission rule, a hook of theirs in the same matcher group
// as shmem's, and an event shmem doesn't use.
const legacyProjectSettings = `{
  "permissions": {
    "allow": ["Bash(make test)"]
  },
  "hooks": {
    "UserPromptSubmit": [
      {
        "hooks": [
          {"type": "command", "command": "shmem hook user-message", "timeout": 10},
          {"type": "command", "command": "./scripts/lint.sh && echo <ok>", "timeout": 5}
        ]
      }
    ],
    "PostToolUse": [
      {"hooks": [{"type": "command", "command": "/usr/local/bin/shmem hook tool-use", "timeout": 10}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "shmem hook response", "timeout": 10}]}
    ],
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "./scripts/guard.sh"}]}
    ]
  },
  "env": {"FOO": "1"}
}
`

// projectWithHooks makes a project directory, the working directory for
// the rest of the test, whose rel settings file holds content.
func projectWithHooks(t *testing.T, rel, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return path
}

// wireUserHooks writes shmem's hooks into the user-level settings, as
// install does.
func wireUserHooks(t *testing.T, claudeDir, flags string) {
	t.Helper()
	settings := mergeHooksIntoSettings(nil, "/opt/bin/shmem", "claude-code")
	if flags != "" {
		for _, event := range hookEventOrder {
			for _, g := range settings["hooks"].(map[string]any)[event].([]any) {
				for _, h := range g.(map[string]any)["hooks"].([]any) {
					hm := h.(map[string]any)
					hm["command"] = hm["command"].(string) + flags
				}
			}
		}
	}
	data, _ := json.MarshalIndent(settings, "", "  ")
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// defaultRootSandbox is installSandbox with the store at the default
// root, ~/.shmem under the sandbox's home, so install writes hooks with
// no --root, as older inits wrote them into projects.
func defaultRootSandbox(t *testing.T) (claudeDir string) {
	t.Helper()
	_, claudeDir, _ = installSandbox(t)
	t.Setenv("SHMEM_ROOT", filepath.Join(os.Getenv("HOME"), ".shmem"))
	return claudeDir
}

func stubGitTracked(t *testing.T, tracked bool) {
	t.Helper()
	prev := gitTracked
	gitTracked = func(string, string) bool { return tracked }
	t.Cleanup(func() { gitTracked = prev })
}

// install --yes removes shmem's entries from the project file and
// nothing else: the user's hooks, other events and other keys stay, in
// their order, unescaped.
func TestInstall_RemovesLeftoverProjectHooks(t *testing.T) {
	claudeDir := defaultRootSandbox(t)
	stubGitTracked(t, false)
	path := projectWithHooks(t, filepath.Join(".claude", "settings.json"), legacyProjectSettings)

	out := runInstallCaptured(t, installOpts{noPrompt: true, noImport: true})

	if !strings.Contains(out, "removed shmem's UserPromptSubmit, PostToolUse, and Stop hooks from .claude/settings.json") {
		t.Errorf("install should report the removal:\n%s", out)
	}
	if strings.Contains(out, "checked in") {
		t.Errorf("an untracked file needs no commit note:\n%s", out)
	}
	got := readFile(t, path)
	if strings.Contains(got, "shmem hook") {
		t.Errorf("shmem's hooks are still in the project file:\n%s", got)
	}
	for _, want := range []string{`"Bash(make test)"`, `./scripts/lint.sh && echo <ok>`, `./scripts/guard.sh`, `"FOO": "1"`} {
		if !strings.Contains(got, want) {
			t.Errorf("project file lost %s:\n%s", want, got)
		}
	}
	if strings.Contains(got, "PostToolUse") || strings.Contains(got, `"Stop"`) {
		t.Errorf("events left with no hooks should go:\n%s", got)
	}
	p, h, e := strings.Index(got, `"permissions"`), strings.Index(got, `"hooks"`), strings.Index(got, `"env"`)
	if !(p < h && h < e) {
		t.Errorf("keys should keep their order (permissions, hooks, env):\n%s", got)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Errorf("project file no longer parses: %v\n%s", err, got)
	}
	if len(shmemHookCommandsForEvent(filepath.Join(claudeDir, "settings.json"), "PostToolUse")) == 0 {
		t.Error("the user-level hooks should stay")
	}
	if got := leftoverProjectHooks("."); len(got) != 0 {
		t.Errorf("nothing should be left over after the removal: %+v", got)
	}
}

// A checked-in file is still edited on a yes, and the user is told to
// commit the change.
func TestInstall_TrackedSettingsAsksForCommit(t *testing.T) {
	defaultRootSandbox(t)
	stubGitTracked(t, true)
	projectWithHooks(t, filepath.Join(".claude", "settings.json"), legacyProjectSettings)

	out := runInstallCaptured(t, installOpts{noPrompt: true, noImport: true})
	for _, want := range []string{"removed shmem's", ".claude/settings.json is checked in: commit the removal", "shmem install"} {
		if !strings.Contains(out, want) {
			t.Errorf("install output missing %q:\n%s", want, out)
		}
	}
}

// On a terminal install asks; a no leaves the file as it was.
func TestInstall_AsksBeforeRemovingLeftoverHooks(t *testing.T) {
	defaultRootSandbox(t)
	stubGitTracked(t, false)
	path := projectWithHooks(t, filepath.Join(".claude", "settings.local.json"), legacyProjectSettings)

	prevAsk, prevConfirm, prevAllow := installCanAsk, installConfirmRemoveHooks, installConfirmAllow
	t.Cleanup(func() {
		installCanAsk, installConfirmRemoveHooks, installConfirmAllow = prevAsk, prevConfirm, prevAllow
	})
	installCanAsk = func() bool { return true }
	installConfirmAllow = func(context.Context) bool { return false }
	var asked []string
	answer := false
	installConfirmRemoveHooks = func(_ context.Context, f leftoverHookFile) bool {
		asked = append(asked, f.Rel)
		return answer
	}

	out := runInstallCaptured(t, installOpts{noImport: true})
	if len(asked) != 1 || asked[0] != filepath.Join(".claude", "settings.local.json") {
		t.Errorf("install should ask once about settings.local.json, asked about %v", asked)
	}
	if !strings.Contains(out, "Left in place") {
		t.Errorf("a no should say how to remove them later:\n%s", out)
	}
	if got := readFile(t, path); got != legacyProjectSettings {
		t.Errorf("a no must leave the file as it was:\n%s", got)
	}

	answer = true
	out = runInstallCaptured(t, installOpts{noImport: true})
	if !strings.Contains(out, "removed shmem's") || strings.Contains(readFile(t, path), "shmem hook") {
		t.Errorf("a yes should remove them:\n%s", out)
	}
}

// With no terminal and no --yes, install says how instead of editing.
func TestInstall_NoTerminalSaysHowToRemove(t *testing.T) {
	defaultRootSandbox(t)
	stubGitTracked(t, false)
	path := projectWithHooks(t, filepath.Join(".claude", "settings.json"), legacyProjectSettings)
	prev := installCanAsk
	t.Cleanup(func() { installCanAsk = prev })
	installCanAsk = func() bool { return false }

	out := runInstallCaptured(t, installOpts{noImport: true})
	if !strings.Contains(out, "shmem install --yes") {
		t.Errorf("install should say how to remove them:\n%s", out)
	}
	if got := readFile(t, path); got != legacyProjectSettings {
		t.Errorf("without a yes the file must not change:\n%s", got)
	}
}

// Both status views name the file and its hooks, and ask for a commit
// when the file is checked in.
func TestStatus_WarnsAboutLeftoverProjectHooks(t *testing.T) {
	claudeDir := defaultRootSandbox(t)
	stubGitTracked(t, true)
	wireUserHooks(t, claudeDir, "")
	projectWithHooks(t, filepath.Join(".claude", "settings.json"), legacyProjectSettings)

	for name, run := range map[string]func(string, bool) error{"status": runPlainStatus, "admin status": runStatus} {
		out := captureStdout(t, func() {
			if err := run("v0.0.0-test", false); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
		for _, want := range []string{
			".claude/settings.json registers shmem's UserPromptSubmit, PostToolUse, and Stop hooks",
			"runs shmem twice",
			"Run 'shmem install' in this directory",
			"commit the removal",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s missing %q:\n%s", name, want, out)
			}
		}
	}
}

// Project hooks are left alone when the user level doesn't cover them:
// with no user-level hooks they are the only capture, and with another
// --root they capture into another store on purpose.
func TestLeftoverProjectHooks_OnlyWhenUserLevelCovers(t *testing.T) {
	claudeDir := defaultRootSandbox(t)
	stubGitTracked(t, false)
	projectWithHooks(t, filepath.Join(".claude", "settings.json"), legacyProjectSettings)

	if got := leftoverProjectHooks("."); len(got) != 0 {
		t.Errorf("no user-level hooks: nothing is a duplicate, got %+v", got)
	}

	wireUserHooks(t, claudeDir, " --root /home/user/other-store")
	if got := leftoverProjectHooks("."); len(got) != 0 {
		t.Errorf("user hooks write to another store: nothing is a duplicate, got %+v", got)
	}

	wireUserHooks(t, claudeDir, "")
	got := leftoverProjectHooks(".")
	if len(got) != 1 || strings.Join(got[0].Events, ",") != "UserPromptSubmit,PostToolUse,Stop" {
		t.Errorf("same store at both levels: want all three events, got %+v", got)
	}
}

// Launched from the directory holding the user-level settings, the
// "project" file is the user's own, never a leftover.
func TestLeftoverProjectHooks_SkipsUserSettings(t *testing.T) {
	defaultRootSandbox(t)
	stubGitTracked(t, false)
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	wireUserHooks(t, claudeDir, "")
	if got := leftoverProjectHooks(home); len(got) != 0 {
		t.Errorf("the user settings are not a project file: %+v", got)
	}
}

// hookKey treats commands that capture the same way as equal, however
// they spell it, and refuses commands that do anything else.
func TestHookKey(t *testing.T) {
	t.Setenv("HOME", "/home/user")
	key := func(cmd string) (string, bool) { return hookKey(normalizeHookCommand(shellFields(cmd))) }
	same, _ := key("/opt/bin/shmem hook tool-use --caller-agent claude-code")
	for _, cmd := range []string{
		"shmem hook tool-use",
		"shmem hook tool-use --caller-agent=claude-code",
		"shmem hook tool-use --root /home/user/.shmem/",
		"shmem hook tool-use --root='/home/user/.shmem' --caller-agent claude-code",
	} {
		if got, ok := key(cmd); !ok || got != same {
			t.Errorf("%q should match the user-level tool-use hook", cmd)
		}
	}
	for _, cmd := range []string{
		"shmem hook tool-use --root /home/user/other",
		"shmem hook tool-use --caller-agent codex",
		"shmem hook response",
	} {
		if got, ok := key(cmd); ok && got == same {
			t.Errorf("%q does something else and must not match", cmd)
		}
	}
	for _, cmd := range []string{
		"shmem hook tool-use && ./notify.sh",
		"shmem hook tool-use --verbose",
	} {
		if _, ok := key(cmd); ok {
			t.Errorf("%q runs more than shmem's capture; it must not be removable", cmd)
		}
	}
}

// Project hooks that run more than the user-level one, or label facts
// with another agent, are kept; the plain duplicate beside them goes.
func TestInstall_KeepsHooksThatDoMore(t *testing.T) {
	defaultRootSandbox(t)
	stubGitTracked(t, false)
	path := projectWithHooks(t, filepath.Join(".claude", "settings.local.json"), `{
  "hooks": {
    "UserPromptSubmit": [{"hooks": [{"type": "command", "command": "shmem hook user-message"}]}],
    "PostToolUse": [{"hooks": [{"type": "command", "command": "shmem hook tool-use --caller-agent local-override"}]}],
    "Stop": [{"hooks": [{"type": "command", "command": "shmem hook response && ./notify.sh"}]}]
  }
}
`)
	// A plain duplicate of an event that also has a hook doing more
	// stays: removing it would make that hook the most specific one.
	if err := os.WriteFile(path, []byte(strings.Replace(readFile(t, path),
		`"Stop": [`, `"Stop": [{"hooks": [{"type": "command", "command": "shmem hook response"}]}, `, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runInstallCaptured(t, installOpts{noPrompt: true, noImport: true})
	if !strings.Contains(out, "removed shmem's UserPromptSubmit hooks from .claude/settings.local.json") {
		t.Errorf("only the plain duplicate should be removed:\n%s", out)
	}
	got := readFile(t, path)
	for _, want := range []string{"--caller-agent local-override", "shmem hook response && ./notify.sh"} {
		if !strings.Contains(got, want) {
			t.Errorf("install removed %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "user-message") {
		t.Errorf("the plain duplicate should be gone:\n%s", got)
	}
	if !strings.Contains(got, `"shmem hook response"`) {
		t.Errorf("the plain Stop hook beside one that does more should stay:\n%s", got)
	}
}

// A covered entry in one project file stays while the other project
// file has a shmem hook for the same event that does something else:
// with the covered one gone, that hook would be the most specific
// registration, and the user-level hook would defer to it.
func TestLeftoverProjectHooks_OtherProjectFileBlocks(t *testing.T) {
	claudeDir := defaultRootSandbox(t)
	stubGitTracked(t, false)
	wireUserHooks(t, claudeDir, "")
	projectWithHooks(t, filepath.Join(".claude", "settings.local.json"), legacyProjectSettings)
	if err := os.WriteFile(filepath.Join(".claude", "settings.json"), []byte(`{"hooks": {"Stop": [{"hooks": [
  {"type": "command", "command": "shmem hook response --root /shared/team-store"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got := leftoverProjectHooks(".")
	if len(got) != 1 || got[0].Rel != filepath.Join(".claude", "settings.local.json") ||
		strings.Join(got[0].Events, ",") != "UserPromptSubmit,PostToolUse" {
		t.Errorf("Stop must not count while settings.json has another shmem Stop hook: %+v", got)
	}
}

// A settings file or .claude directory a repo ships as a symlink is
// never read as the project's, nor edited: it could point at a file
// outside the repo, such as another agent's hooks.
func TestLeftoverProjectHooks_RefusesSymlinks(t *testing.T) {
	claudeDir := defaultRootSandbox(t)
	stubGitTracked(t, false)
	wireUserHooks(t, claudeDir, "")
	outside := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.WriteFile(outside, []byte(legacyProjectSettings), 0o600); err != nil {
		t.Fatal(err)
	}

	// The file is a link.
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(proj, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	// The directory is a link.
	proj2 := t.TempDir()
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(proj2, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(outside, filepath.Join(filepath.Dir(outside), "settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(filepath.Dir(outside), "settings.json"), outside); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{proj, proj2} {
		if got := leftoverProjectHooks(p); len(got) != 0 {
			t.Errorf("%s: a symlinked settings path must not count: %+v", p, got)
		}
		err := removeLeftoverHooks(leftoverHookFile{
			Path: filepath.Join(p, ".claude", "settings.json"), Rel: filepath.Join(".claude", "settings.json"),
			Events: hookEventOrder,
		})
		if err == nil {
			t.Errorf("%s: removal through a symlink should be refused", p)
		}
	}
	if got := readFile(t, outside); got != legacyProjectSettings {
		t.Errorf("the file outside the repo changed:\n%s", got)
	}
}

// gitTracked asks git, and says no outside a repository.
func TestGitTracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	rel := filepath.Join(".claude", "settings.json")
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rel), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if gitTracked(dir, rel) {
		t.Error("outside a repository nothing is tracked")
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", rel}} {
		c := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Skipf("git %v: %v\n%s", args, err, out)
		}
	}
	if !gitTracked(dir, rel) {
		t.Error("an added file is tracked")
	}
	if gitTracked(dir, filepath.Join(".claude", "settings.local.json")) {
		t.Error("a missing file is not tracked")
	}
}
