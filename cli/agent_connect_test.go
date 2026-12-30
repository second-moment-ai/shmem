package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func plantBin(t *testing.T, binDir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func codexHooksWired(t *testing.T) bool {
	t.Helper()
	dir, err := codexHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return fileMentions(filepath.Join(dir, "hooks.json"), "shmem hook")
}

// An agent installed after `shmem install` is wired the next time shmem
// runs, once.
func TestConnectNewAgents_WiresAgentInstalledSinceSetup(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	if codexHooksWired(t) {
		t.Fatal("Codex wasn't installed yet; install shouldn't have wired it")
	}

	plantBin(t, binDir, "codex")
	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "connected Codex") {
		t.Errorf("want a line saying Codex was connected; got %q", out.String())
	}
	if !codexHooksWired(t) {
		t.Error("Codex hooks should be wired")
	}

	out.Reset()
	connectNewAgents(&out)
	if out.Len() != 0 {
		t.Errorf("an agent is connected only once; got %q", out.String())
	}
}

// A machine set up before shmem recorded its agents is recorded, not
// wired: whatever is on it was there already, wired or not by the user's
// choice. An agent on it that isn't saving to memory is mentioned once,
// so a missing capture doesn't go unnoticed.
func TestConnectNewAgents_UnrecordedMachineOnlyRecords(t *testing.T) {
	_, claudeDir, binDir := installSandbox(t)
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"),
		[]byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"shmem hook claude-stop"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plantBin(t, binDir, "codex")

	var out bytes.Buffer
	connectNewAgents(&out)
	if codexHooksWired(t) {
		t.Error("first look must not wire anything")
	}
	got := out.String()
	want := "shmem: found Codex, but it isn't saving to memory. To connect it: shmem install --for codex-cli\n"
	if got != want {
		t.Errorf("want one line for the unwired agent only\n got %q\nwant %q", got, want)
	}

	out.Reset()
	connectNewAgents(&out)
	if out.Len() != 0 {
		t.Errorf("the notice is shown once; got %q", out.String())
	}
	f, ok := loadAgentsSeen()
	if !ok {
		t.Fatal("agents.json should exist after the first look")
	}
	if _, seen := f.Seen["codex-cli"]; !seen {
		t.Errorf("Codex should be recorded as seen: %+v", f.Seen)
	}
}

// A hook's connect run has nobody to tell, so a notice it finds waits for
// the next run a person sees, and is shown there once.
func TestConnectNewAgents_NoticeFromHookWaitsForAPerson(t *testing.T) {
	_, _, binDir := installSandbox(t)
	plantBin(t, binDir, "codex")

	connectNewAgents(io.Discard)

	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "found Codex, but it isn't saving to memory") {
		t.Errorf("the hook's notice should reach the next interactive run; got %q", out.String())
	}
	out.Reset()
	connectNewAgents(&out)
	if out.Len() != 0 {
		t.Errorf("a delivered notice isn't repeated; got %q", out.String())
	}
}

// A wired OpenCode counts as configured, so it isn't reported as unwired.
func TestDetectConfiguredHosts_OpenCode(t *testing.T) {
	installSandbox(t)
	if slices.Contains(detectConfiguredHosts(), "opencode") {
		t.Fatal("nothing is wired yet")
	}
	if err := writeOpenCodeMCPConfig(filepath.Join(openCodeConfigDir(), "opencode.json"), "/usr/local/bin/shmem-mcp", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(detectConfiguredHosts(), "opencode") {
		t.Errorf("wired OpenCode missing from configured hosts: %v", detectConfiguredHosts())
	}
}

// From a hook, the check runs at most once a day, and the work goes to a
// detached process rather than the hook's own time budget.
func TestMaybeConnectNewAgents_HookSpawnsAtMostDaily(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")
	spawned := 0
	orig := spawnConnectAgents
	spawnConnectAgents = func() { spawned++ }
	t.Cleanup(func() { spawnConnectAgents = orig })

	hook := &cobra.Command{Use: "hook"}
	sub := &cobra.Command{Use: "stop"}
	hook.AddCommand(sub)

	maybeConnectNewAgents(sub)
	if spawned != 0 {
		t.Fatal("install just checked; a hook shouldn't check again within the day")
	}

	f, _ := loadAgentsSeen()
	f.CheckedAt = time.Now().Add(-2 * hookConnectInterval)
	saveAgentsSeen(f)
	maybeConnectNewAgents(sub)
	if spawned != 1 {
		t.Errorf("a day later, with a new agent, the hook should spawn the connect; spawned=%d", spawned)
	}
	if codexHooksWired(t) {
		t.Error("the hook itself must not wire or import; that's the detached process's job")
	}
}

// install --no-import carries forward: an agent connected later is wired,
// but its history isn't imported.
func TestConnectNewAgents_HonorsNoImport(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	if f, _ := loadAgentsSeen(); !f.NoImport {
		t.Fatal("agents.json should record --no-import")
	}
	plantBin(t, binDir, "codex")
	var out bytes.Buffer
	connectNewAgents(&out)
	if !codexHooksWired(t) || strings.Contains(out.String(), "imported") {
		t.Errorf("want Codex wired without an import; out=%q", out.String())
	}
}

// Plumbing and other-database runs don't connect anything.
func TestMaybeConnectNewAgents_SkipsPlumbingAndOtherDBs(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")

	root := &cobra.Command{Use: "shmem"}
	complete := &cobra.Command{Use: cobra.ShellCompRequestCmd, Hidden: true}
	ask := &cobra.Command{Use: "ask"}
	root.AddCommand(complete, ask)

	maybeConnectNewAgents(complete)
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	maybeConnectNewAgents(ask)
	if codexHooksWired(t) {
		t.Error("completion and a SHMEM_DB_PATH run shouldn't connect agents")
	}

	t.Setenv("SHMEM_DB_PATH", "")
	maybeConnectNewAgents(ask)
	if !codexHooksWired(t) {
		t.Error("a normal command should connect the new agent")
	}
}

// The hidden top-level aliases are typed by people (`shmem status` is in
// the docs), so they connect agents like any other command.
func TestMaybeConnectNewAgents_HiddenAliasConnects(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")

	status, _, err := NewRootCmd("test").Find([]string{"status"})
	if err != nil || !status.Hidden || status.Parent().Name() != "shmem" {
		t.Fatalf("want the hidden top-level status alias; got %v (err %v)", status, err)
	}
	maybeConnectNewAgents(status)
	if !codexHooksWired(t) {
		t.Error("`shmem status` should connect the new agent")
	}
}

// An agent whose wiring fails isn't recorded, so the next run retries it.
func TestConnectNewAgents_RetriesFailedWiring(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")
	dir, err := codexHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(dir, "hooks.json")
	if err := os.WriteFile(hooks, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "found Codex, but couldn't connect it") {
		t.Fatalf("want the failure reported; got %q", out.String())
	}
	if f, _ := loadAgentsSeen(); !f.Seen["codex-cli"].IsZero() {
		t.Fatal("a failed agent must not be recorded as seen")
	}

	if err := os.Remove(hooks); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "connected Codex") || !codexHooksWired(t) {
		t.Errorf("the next run should retry and connect Codex; got %q", out.String())
	}
}

// An agent install itself couldn't wire stays unseen, so the next run
// retries it once the user fixes what blocked it.
func TestInstall_FailedWiringIsRetriedLater(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	plantBin(t, binDir, "codex")
	dir, err := codexHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(dir, "hooks.json")
	if err := os.WriteFile(hooks, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})
	if strings.Contains(out, "no supported agents found") {
		t.Errorf("Codex was found, just not wired:\n%s", out)
	}
	if f, _ := loadAgentsSeen(); !f.Seen["codex-cli"].IsZero() {
		t.Fatal("install must not record an agent it failed to wire")
	}

	if err := os.Remove(hooks); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	connectNewAgents(&buf)
	if !strings.Contains(buf.String(), "connected Codex") || !codexHooksWired(t) {
		t.Errorf("the next run should connect Codex; got %q", buf.String())
	}
}

// Connecting an agent also looks for an LLM, as install does: with none set
// up, a new Claude Code's sign-in is adopted for answers.
func TestConnectNewAgents_AdoptsNewAgentForQA(t *testing.T) {
	root, claudeDir, binDir := installSandbox(t)
	os.RemoveAll(claudeDir) // no Claude Code at install
	runInstallCaptured(t, installOpts{noImport: true})
	fake := "#!/bin/sh\nif [ \"$1\" = auth ]; then echo '{\"loggedIn\": true}'; fi\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "connected Claude Code") ||
		!strings.Contains(out.String(), "answering through your Claude Code sign-in") {
		t.Errorf("want Claude Code connected and adopted for answers; got %q", out.String())
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(env), "SHMEM_QA_PROVIDER=claude-cli") {
		t.Errorf(".env should record the adopted provider; got:\n%s", env)
	}
}

// With an LLM already set up, connecting an agent leaves it alone.
func TestConnectNewAgents_KeepsExistingQA(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")

	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "connected Codex") || strings.Contains(out.String(), "answering through") {
		t.Errorf("want Codex connected without touching QA; got %q", out.String())
	}
}

// An agent a new release learns to wire may have been on the machine all
// along, so upgrading must not wire it unasked: it is recorded and
// suggested. One that appears after that is connected as usual.
func TestConnectNewAgents_NewlySupportedAgentIsSuggestedNotWired(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})

	// agents.json as a release before Antigravity support wrote it.
	f, _ := loadAgentsSeen()
	f.Hosts = nil
	saveAgentsSeen(f)
	plantBin(t, binDir, "agy")

	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "shmem install --for antigravity") {
		t.Errorf("want a suggestion to wire Antigravity; got %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(antigravityConfigDir(), "hooks.json")); err == nil {
		t.Error("Antigravity was wired without being asked")
	}
	out.Reset()
	connectNewAgents(&out)
	if out.Len() != 0 {
		t.Errorf("the suggestion should be made once; got %q", out.String())
	}
}

// Muse found after setup isn't wired from a hook: its capture job is a
// step only its agent can take, so shmem says how instead of claiming it
// connected Muse.
func TestConnectNewAgents_MuseIsSuggestedNotWired(t *testing.T) {
	installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})

	t.Setenv("HATCH_API_SOCKET", "/run/hatch.sock")
	var out bytes.Buffer
	connectNewAgents(&out)
	if !strings.Contains(out.String(), "shmem install --for muse") || strings.Contains(out.String(), "connected Muse") {
		t.Errorf("want a suggestion to run install --for muse; got %q", out.String())
	}
	if museConfigured() {
		t.Error("the connector shouldn't be written from a hook")
	}

	out.Reset()
	connectNewAgents(&out)
	if out.Len() != 0 {
		t.Errorf("Muse is suggested once; got %q", out.String())
	}
}

// Hooks start detached runs with stderr on the null device; their notices
// wait in the queue instead of printing to nowhere.
func TestNoticeOut_NullStderrQueues(t *testing.T) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	saved := os.Stderr
	defer func() { os.Stderr = saved }()

	os.Stderr = null
	if noticeOut() != io.Discard {
		t.Error("stderr on the null device: want io.Discard")
	}
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	os.Stderr = f
	if noticeOut() == io.Discard {
		t.Error("stderr on a file: want it printed")
	}
}

// An agent connected by a run nobody reads is still reported, to the next
// run someone does.
func TestConnectNewAgents_ReportWaitsForAReader(t *testing.T) {
	_, _, binDir := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")
	connectNewAgents(io.Discard)
	for i, want := range []int{1, 0} {
		var out bytes.Buffer
		connectNewAgents(&out)
		if got := strings.Count(out.String(), "connected Codex"); got != want {
			t.Errorf("run %d: reported %d times, want %d: %q", i+1, got, want, out.String())
		}
	}
}
