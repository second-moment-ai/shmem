package cli

import (
	"bytes"
	"os"
	"path/filepath"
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

// A machine set up before shmem recorded its agents is only recorded:
// whatever is on it was there already, wired or not by the user's choice.
func TestConnectNewAgents_UnrecordedMachineOnlyRecords(t *testing.T) {
	_, _, binDir := installSandbox(t)
	plantBin(t, binDir, "codex")

	var out bytes.Buffer
	connectNewAgents(&out)
	if out.Len() != 0 || codexHooksWired(t) {
		t.Errorf("first look should only record; out=%q wired=%v", out.String(), codexHooksWired(t))
	}
	f, ok := loadAgentsSeen()
	if !ok {
		t.Fatal("agents.json should exist after the first look")
	}
	if _, seen := f.Seen["codex-cli"]; !seen {
		t.Errorf("Codex should be recorded as seen: %+v", f.Seen)
	}
}

// From a hook, the check runs at most once a day.
func TestMaybeConnectNewAgents_HookRateLimited(t *testing.T) {
	_, _, binDir := installSandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	runInstallCaptured(t, installOpts{noImport: true})
	plantBin(t, binDir, "codex")

	hook := &cobra.Command{Use: "hook"}
	sub := &cobra.Command{Use: "stop"}
	hook.AddCommand(sub)

	maybeConnectNewAgents(sub)
	if codexHooksWired(t) {
		t.Fatal("install just checked; a hook shouldn't check again within the day")
	}

	f, _ := loadAgentsSeen()
	f.CheckedAt = time.Now().Add(-2 * hookConnectInterval)
	saveAgentsSeen(f)
	maybeConnectNewAgents(sub)
	if !codexHooksWired(t) {
		t.Error("a day later, the hook should connect Codex")
	}
}
