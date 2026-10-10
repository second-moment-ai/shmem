package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeClaudeSettings drops a settings.json registering one shmem hook
// command at dir/.claude/settings.json and returns dir.
func writeClaudeSettings(t *testing.T, dir, command string) string {
	t.Helper()
	claudeDir := filepath.Join(dir, ".claude")
	if err := os.MkdirAll(claudeDir, 0700); err != nil {
		t.Fatal(err)
	}
	body := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"` + command + `"}]}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The silent-failure shape exactly: a hook is registered, so every "are hooks
// configured" check says yes, but the binary it names cannot be run. Capture
// is dead and status has to say so.
func TestCaptureHealth_RegisteredButUnrunnableIsBroken(t *testing.T) {
	cwd := t.TempDir()
	missing := filepath.Join(t.TempDir(), "nowhere", "shmem")
	writeClaudeSettings(t, cwd, missing+" hook user-message")
	t.Setenv("HOME", t.TempDir())

	// Note the live capture: an install can have facts and still be
	// broken going forward, so recency must not rescue the verdict.
	health := assessCapture(cwd, time.Now(), true)

	if got := health.State(); got != captureBroken {
		t.Fatalf("expected %q, got %q", captureBroken, got)
	}
	if !strings.Contains(health.Summary(), "nothing is being captured") {
		t.Errorf("summary must say capture is dead; got %q", health.Summary())
	}
	if !strings.Contains(health.Summary(), missing) {
		t.Errorf("summary must name the unresolvable binary; got %q", health.Summary())
	}
	if !strings.Contains(health.Advice(), "shmem init") {
		t.Errorf("a broken hook needs remediation; got %q", health.Advice())
	}
}

// A bare name is the configuration the fix exists to stop writing. Even when
// it resolves in the shell running status, it may not resolve in the agent's
// hook subprocess — that asymmetry is the whole bug — so it is reported as
// fragile rather than fine.
func TestCaptureHealth_BareNameIsAtRiskEvenWhenResolvable(t *testing.T) {
	binDir := t.TempDir()
	writeFakeBinary(t, binDir, "shmem")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cwd := writeClaudeSettings(t, t.TempDir(), "shmem hook user-message")
	t.Setenv("HOME", t.TempDir())

	health := assessCapture(cwd, time.Now().Add(-2*time.Minute), true)

	if got := health.State(); got != captureAtRisk {
		t.Fatalf("expected %q, got %q", captureAtRisk, got)
	}
	if !strings.Contains(health.Advice(), "absolute path") {
		t.Errorf("advice should point at absolute paths; got %q", health.Advice())
	}
}

// An absolute, runnable command with live facts behind it is the good state,
// and it must read as unambiguously fine — a status page that nags when
// nothing is wrong trains people to ignore it.
func TestCaptureHealth_AbsoluteRunnableWithLiveFactsIsWorking(t *testing.T) {
	binDir := t.TempDir()
	bin := writeFakeBinary(t, binDir, "shmem")
	cwd := writeClaudeSettings(t, t.TempDir(), bin+" hook user-message")
	t.Setenv("HOME", t.TempDir())

	health := assessCapture(cwd, time.Now().Add(-90*time.Second), true)

	if got := health.State(); got != captureWorking {
		t.Fatalf("expected %q, got %q", captureWorking, got)
	}
	if health.Advice() != "" {
		t.Errorf("a healthy pipeline needs no advice; got %q", health.Advice())
	}
}

// Runnable, but nothing has ever arrived live. This is the state a machine
// sits in when hooks were just installed — and also the state it sits in when
// they are registered, runnable, and still not firing for some other reason.
func TestCaptureHealth_RunnableWithNoLiveFactsIsUnproven(t *testing.T) {
	binDir := t.TempDir()
	bin := writeFakeBinary(t, binDir, "shmem")
	cwd := writeClaudeSettings(t, t.TempDir(), bin+" hook user-message")
	t.Setenv("HOME", t.TempDir())

	health := assessCapture(cwd, time.Time{}, false)

	if got := health.State(); got != captureUnproven {
		t.Fatalf("expected %q, got %q", captureUnproven, got)
	}
	// Imported history is exactly what makes this state look healthy, so
	// the advice has to name it.
	if !strings.Contains(health.Advice(), "Imported history does not count") {
		t.Errorf("advice must rule out imports as evidence; got %q", health.Advice())
	}
}

// No shmem hook anywhere. A hook belonging to another tool must not be
// mistaken for one of ours.
func TestCaptureHealth_ForeignHooksAreNotOurs(t *testing.T) {
	cwd := writeClaudeSettings(t, t.TempDir(), "some-other-tool hook user-message")
	t.Setenv("HOME", t.TempDir())

	if got := assessCapture(cwd, time.Time{}, false).State(); got != captureNotConfigured {
		t.Fatalf("expected %q, got %q", captureNotConfigured, got)
	}
}

// One binary registered across three events is one problem. Repeating it
// three times in the summary would bury the fix under its own repetition.
func TestCaptureHealth_OneBinaryReportedOncePerBinary(t *testing.T) {
	cwd := t.TempDir()
	missing := filepath.Join(t.TempDir(), "gone", "shmem")
	claudeDir := filepath.Join(cwd, ".claude")
	if err := os.MkdirAll(claudeDir, 0700); err != nil {
		t.Fatal(err)
	}
	body := `{"hooks":{
		"UserPromptSubmit":[{"hooks":[{"command":"` + missing + ` hook user-message"}]}],
		"PostToolUse":[{"hooks":[{"command":"` + missing + ` hook tool-use"}]}],
		"Stop":[{"hooks":[{"command":"` + missing + ` hook response"}]}]
	}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())

	health := assessCapture(cwd, time.Time{}, false)
	if len(health.Registrations) != 1 {
		t.Fatalf("expected one registration per distinct binary, got %d", len(health.Registrations))
	}
}
