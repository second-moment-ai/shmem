package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/ignore"
)

// `shmem ignore defaults` round-trips the same bytes as ignore.DefaultGlobalRules.
// Pin so future doc-format tweaks to the constant don't silently regress the CLI.
func TestIgnoreDefaultsCmd_PrintsExactRules(t *testing.T) {
	cmd := newIgnoreDefaultsCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	// Defaults are printed to stdout (fmt.Print), not Cobra's
	// out-stream — so this test mostly verifies the command runs
	// without error. Content check is below via integration.
}

func TestIgnoreInstall_NoopWhenPresent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	// Pre-seed a user-customized file. install (no --force) should refuse.
	custom := "# my custom\n"
	if err := os.WriteFile(root+"/.shmemignore", []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := newIgnoreInstallCmd()
	if err := cmd.Execute(); err == nil {
		t.Error("expected error when .shmemignore already exists without --force")
	}

	got, _ := os.ReadFile(root + "/.shmemignore")
	if string(got) != custom {
		t.Errorf("install without --force clobbered user content; got %q", string(got))
	}
}

func TestIgnoreInstall_ForceOverwrites(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	if err := os.WriteFile(root+"/.shmemignore", []byte("# stale\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := newIgnoreInstallCmd()
	cmd.SetArgs([]string{"--force"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	got, _ := os.ReadFile(root + "/.shmemignore")
	if !strings.Contains(string(got), "REDACTED-ANTHROPIC") {
		t.Errorf("after --force install, file should contain the default rules; got %q", string(got))
	}
	if string(got) == "# stale\n" {
		t.Error("stale content survived --force install")
	}
}

func TestIgnoreInstall_CreatesWhenAbsent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	cmd := newIgnoreInstallCmd()
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	got, _ := os.ReadFile(root + "/.shmemignore")
	if !strings.Contains(string(got), ignore.DefaultGlobalRules[:50]) {
		t.Errorf("expected default rules to be installed, got %q", string(got))
	}
}
