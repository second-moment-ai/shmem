package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHookFailuresLine(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	if got := hookFailuresLine(root, now); got != "" {
		t.Fatalf("no file: got %q, want empty", got)
	}

	lines := []string{
		now.Add(-10*24*time.Hour).Format(time.RFC3339) + "\topencode\ttoo old",
		"not a record",
		now.Add(-2*time.Hour).Format(time.RFC3339) + "\topencode\tshmem hook response exited 1",
		now.Add(-1*time.Hour).Format(time.RFC3339Nano) + "\topencode\tshmem hook user-message failed: spawnSync shmem ENOENT",
	}
	if err := os.WriteFile(filepath.Join(root, hookErrorsFile), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := hookFailuresLine(root, now)
	for _, want := range []string{"opencode capture failed 2 times", "spawnSync shmem ENOENT"} {
		if !strings.Contains(got, want) {
			t.Errorf("got %q, want it to contain %q", got, want)
		}
	}
	if strings.Contains(got, "too old") {
		t.Errorf("got %q, included a failure outside the window", got)
	}
}
