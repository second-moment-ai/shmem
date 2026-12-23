package mcpserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/telemetry"
)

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

func TestUpdateNotice(t *testing.T) {
	t.Run("dev build is silent", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		if got := updateNotice("dev", RequestScope{}); got != "" {
			t.Errorf("dev: got %q, want empty", got)
		}
	})

	t.Run("no cached check is silent", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		if got := updateNotice("0.2.35", RequestScope{}); got != "" {
			t.Errorf("no cache: got %q, want empty", got)
		}
	})

	t.Run("current version is silent", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeUpdateState(t, "v0.2.35")
		if got := updateNotice("0.2.35", RequestScope{}); got != "" {
			t.Errorf("current: got %q, want empty", got)
		}
	})

	t.Run("behind emits the notice", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeUpdateState(t, "v9.9.9")
		got := updateNotice("0.2.35", RequestScope{})
		for _, want := range []string{"v0.2.35", "v9.9.9", "shmem upgrade"} {
			if !strings.Contains(got, want) {
				t.Errorf("behind: missing %q in %q", want, got)
			}
		}
		if !strings.HasPrefix(got, "\n\n") {
			t.Errorf("notice must be a trailing block (start with blank line); got %q", got)
		}
	})
}

func TestPingLatestHonorsUpdateCheckOptOut(t *testing.T) {
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	if pingLatest() != nil {
		t.Error("pingLatest() is set with SHMEM_NO_UPDATE_CHECK=1; /v1/ping would still fetch from GitHub")
	}
}

func TestPingLatestHonorsTelemetryOff(t *testing.T) {
	t.Setenv("SHMEM_TELEMETRY", "off")
	// telemetry caches the resolved setting for the life of the process,
	// and any earlier test that reaches telemetry (a recall fires the
	// first-read activation) has already latched it with the variable
	// unset. Drop the cache so this read sees "off", and again afterwards
	// so "off" doesn't leak into later tests.
	telemetry.Invalidate()
	t.Cleanup(telemetry.Invalidate)
	if pingLatest() != nil {
		t.Error("pingLatest() is set with SHMEM_TELEMETRY=off; /v1/ping would still fetch from GitHub")
	}
}

func writeNoticeState(t *testing.T, notices string) {
	t.Helper()
	// Operator notices are gated on update.Allowed, which is false under
	// CI (telemetry.VersionChecksAllowed). Clear the CI variables and the
	// cached telemetry setting so these tests see a person's machine on
	// a runner too, and drop the cache again so the state doesn't leak.
	for _, k := range telemetry.CIEnvVars {
		t.Setenv(k, "")
	}
	telemetry.Invalidate()
	t.Cleanup(telemetry.Invalidate)
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".shmem")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := `{"last_check":"` + now + `","latest_version":"v0.2.35","notices_fetched":"` + now + `","notices":` + notices + `}`
	if err := os.WriteFile(filepath.Join(dir, ".update-check.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateNoticeListsOperatorNotices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNoticeState(t, `[{"id":"swap","severity":"critical","text":"restart your agent"}]`)

	got := updateNotice("0.2.35", RequestScope{})
	if !strings.Contains(got, "shmem notice (critical): restart your agent") {
		t.Errorf("local get_stats: %q, want the notice", got)
	}
	// get_stats lists it every time; it doesn't spend the rate limit.
	if again := updateNotice("0.2.35", RequestScope{}); again != got {
		t.Errorf("second get_stats: %q, want %q", again, got)
	}
	if remote := updateNotice("0.2.35", RequestScope{User: "alice"}); remote != "" {
		t.Errorf("remote get_stats: %q, want nothing: the notice is about this machine's binary", remote)
	}
}

func TestOperatorNoticeOncePerDay(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeNoticeState(t, `[{"id":"swap","severity":"critical","text":"restart your agent"}]`)

	if got := operatorNotice("0.2.35", RequestScope{User: "alice"}); got != "" {
		t.Errorf("remote caller got %q", got)
	}
	got := operatorNotice("0.2.35", RequestScope{})
	if !strings.HasPrefix(got, "\n\nshmem notice (critical): restart your agent") {
		t.Errorf("first read: %q, want a trailing notice block", got)
	}
	if again := operatorNotice("0.2.35", RequestScope{}); again != "" {
		t.Errorf("second read the same day: %q, want nothing", again)
	}
}
