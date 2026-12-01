package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// askAllow makes install able to ask, answering yes or no, and counts
// the questions.
func askAllow(t *testing.T, yes bool) *int {
	t.Helper()
	asked := 0
	prevAsk, prevCan := installConfirmAllow, installCanAsk
	installConfirmAllow = func(context.Context) bool { asked++; return yes }
	installCanAsk = func() bool { return true }
	t.Cleanup(func() { installConfirmAllow, installCanAsk = prevAsk, prevCan })
	return &asked
}

func TestInstall_AsksOnceToAllowMemoryTools(t *testing.T) {
	for _, yes := range []bool{true, false} {
		_, claudeDir, _ := installSandbox(t)
		asked := askAllow(t, yes)
		opts := installOpts{noImport: true, provider: "mock"}

		out := runInstallCaptured(t, opts)
		settings := readFile(t, filepath.Join(claudeDir, "settings.json"))
		if got := strings.Contains(settings, "mcp__shmem__add_memory"); got != yes {
			t.Errorf("yes=%v: add_memory allowed = %v:\n%s", yes, got, settings)
		}
		if strings.Contains(settings, "share") {
			t.Errorf("yes=%v: a sharing tool is allowed:\n%s", yes, settings)
		}
		if yes && !strings.Contains(out, "memory tools allowed") {
			t.Errorf("no confirmation line:\n%s", out)
		}

		runInstallCaptured(t, opts)
		if *asked != 1 {
			t.Errorf("yes=%v: asked %d times over two installs", yes, *asked)
		}
	}
}

func TestInstall_WithoutTerminalSaysHowToAllow(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock", noPrompt: true})
	if !strings.Contains(out, "shmem install --allow-memory-tools") {
		t.Errorf("no hint:\n%s", out)
	}
	if strings.Contains(readFile(t, filepath.Join(claudeDir, "settings.json")), "mcp__shmem__") {
		t.Error("allowed the memory tools without being asked to")
	}
}

func TestInstall_AllowMemoryToolsFlag(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"permissions": {"allow": ["Bash(ls)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runInstallCaptured(t, installOpts{noImport: true, provider: "mock", allowMemory: "yes"})
	if !strings.Contains(readFile(t, settingsPath), "mcp__shmem__add_memory") {
		t.Fatal("--allow-memory-tools didn't allow the tools")
	}
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock", allowMemory: "no"})
	settings := readFile(t, settingsPath)
	if strings.Contains(settings, "mcp__shmem__") || !strings.Contains(settings, "Bash(ls)") {
		t.Errorf("--allow-memory-tools=no left:\n%s", settings)
	}
	if !strings.Contains(out, "removed the") {
		t.Errorf("no removal line:\n%s", out)
	}
}

// The sign-in question reads through inputLines, the reader an earlier
// install question started, so it gets the next line rather than losing
// it to that reader.
func TestConfirmSignInSharesInstallReader(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevInput, prevCan := loginInput, installCanAsk
	loginInput, installCanAsk = r, func() bool { return true }
	t.Cleanup(func() { loginInput, installCanAsk = prevInput, prevCan; r.Close() })
	if _, err := w.WriteString("n\ny\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if got := <-inputLines(); got != "n" { // the allow question's answer
		t.Fatalf("first line = %q", got)
	}
	var yes bool
	captureStdout(t, func() { yes = confirmSignInOnTerminal(context.Background()) })
	if !yes {
		t.Error("sign-in question didn't get its answer")
	}
	captureStdout(t, func() { yes = confirmSignInOnTerminal(context.Background()) })
	if yes {
		t.Error("ended input read as yes")
	}
}
