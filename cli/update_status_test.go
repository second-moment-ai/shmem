package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeUpdateState writes the update check's cached state file into the
// current (test-swapped) HOME.
func writeUpdateState(t *testing.T, latest string) {
	t.Helper()
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".shmem")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{
		"last_check":     time.Now().UTC(),
		"latest_version": latest,
	})
	if err := os.WriteFile(filepath.Join(dir, ".update-check.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateStatusLine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	t.Run("dev build", func(t *testing.T) {
		if got := updateStatusLine("dev", true); !strings.Contains(got, "dev build") {
			t.Errorf("dev build: got %q", got)
		}
	})

	t.Run("no cache, no probe", func(t *testing.T) {
		if got := updateStatusLine("0.2.35 (abc123)", false); !strings.Contains(got, "--no-probe") {
			t.Errorf("no-probe: got %q", got)
		}
	})

	t.Run("no cache, opted out", func(t *testing.T) {
		t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
		if got := updateStatusLine("0.2.35 (abc123)", true); !strings.Contains(got, "update check disabled") {
			t.Errorf("opted out: got %q", got)
		}
	})

	t.Run("behind cached latest", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeUpdateState(t, "v9.9.9")
		got := updateStatusLine("0.2.35 (abc123)", false)
		for _, want := range []string{"v0.2.35", "v9.9.9", "shmem upgrade"} {
			if !strings.Contains(got, want) {
				t.Errorf("behind: missing %q in %q", want, got)
			}
		}
	})

	t.Run("at cached latest", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeUpdateState(t, "v0.2.35")
		if got := updateStatusLine("0.2.35 (abc123)", false); !strings.Contains(got, "(latest)") {
			t.Errorf("current: got %q", got)
		}
	})
}
