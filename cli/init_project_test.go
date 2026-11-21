package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runInitCmdCaptured(t *testing.T, args ...string) string {
	t.Helper()
	cmd := newInitCmd()
	cmd.SetArgs(args)
	var err error
	out := captureStdout(t, func() { err = cmd.Execute() })
	if err != nil {
		t.Fatalf("shmem init %v: %v\n%s", args, err, out)
	}
	return out
}

func TestInit_FreshMachineInstallsThenMarksProject(t *testing.T) {
	installSandbox(t)
	repo := filepath.Join(t.TempDir(), "My Repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	out := runInitCmdCaptured(t, "--no-import")

	if !strings.Contains(out, "Welcome to shmem") {
		t.Errorf("a machine without shmem should be set up first:\n%s", out)
	}
	marker, _ := os.ReadFile(filepath.Join(repo, ".shmem", "project"))
	if got := strings.TrimSpace(string(marker)); got != sanitizeProjectName("My Repo") {
		t.Errorf(".shmem/project = %q, want the directory's name", got)
	}
	for _, f := range []string{".mcp.json", ".claude", "CLAUDE.md", "AGENTS.md"} {
		if _, err := os.Stat(filepath.Join(repo, f)); err == nil {
			t.Errorf("init should write nothing in the repo but .shmem/project; found %s", f)
		}
	}
}

func TestInit_SetUpMachineOnlyMarksProject(t *testing.T) {
	installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	repo := t.TempDir()
	t.Chdir(repo)

	out := runInitCmdCaptured(t, "team-notes")

	if strings.Contains(out, "Welcome to shmem") {
		t.Errorf("install shouldn't rerun on a machine that's set up:\n%s", out)
	}
	marker, _ := os.ReadFile(filepath.Join(repo, ".shmem", "project"))
	if strings.TrimSpace(string(marker)) != "team-notes" {
		t.Errorf("the named project should be recorded, got %q", marker)
	}

	again := runInitCmdCaptured(t)
	if !strings.Contains(again, `already the shmem project "team-notes"`) {
		t.Errorf("rerunning should report the existing project:\n%s", again)
	}
}

// A machine set up by the old project-scoped init has ~/.shmem/.env but
// hooks only in that one repo, so init must still install user-level.
func TestInit_OldProjectScopedSetupStillInstalls(t *testing.T) {
	installSandbox(t)
	if err := writeCallerIdentityToEnv(); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	t.Chdir(repo)

	out := runInitCmdCaptured(t, "--no-import")

	if !strings.Contains(out, "Welcome to shmem") {
		t.Errorf("a .env without user-level wiring should still get install:\n%s", out)
	}
}

// An older user-level install left hooks in the Claude settings but no
// agents.json; that machine is set up.
func TestInit_UserLevelHooksCountAsSetUp(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	settings := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"shmem hook user-message"}]}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if !machineWired() {
		t.Fatal("user-level shmem hooks should count as set up")
	}
	repo := t.TempDir()
	t.Chdir(repo)

	if out := runInitCmdCaptured(t, "notes"); strings.Contains(out, "Welcome to shmem") {
		t.Errorf("install shouldn't rerun on a machine with user-level hooks:\n%s", out)
	}
}

func TestInit_GlobalIsInstall(t *testing.T) {
	installSandbox(t)
	repo := t.TempDir()
	t.Chdir(repo)

	out := runInitCmdCaptured(t, "--global", "--no-import")

	if !strings.Contains(out, "Welcome to shmem") {
		t.Errorf("--global should run install:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(repo, ".shmem")); err == nil {
		t.Error("--global shouldn't mark the directory as a project")
	}
}
