package telemetry

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInCI(t *testing.T) {
	// Clear every CI var so the ambient environment (this test may itself
	// run under GitHub Actions) doesn't decide the outcome.
	for _, k := range CIEnvVars {
		t.Setenv(k, "")
	}

	if inCI() {
		t.Fatal("inCI() = true with all CI vars cleared")
	}

	tests := []struct {
		name string
		key  string
		val  string
		want bool
	}{
		{"github actions", "GITHUB_ACTIONS", "true", true},
		{"generic ci", "CI", "true", true},
		{"generic ci numeric", "CI", "1", true},
		{"jenkins url", "JENKINS_URL", "http://jenkins.local", true},
		{"buildkite", "BUILDKITE", "true", true},
		// Some tooling sets CI=false to mean "not CI" — honor that
		// rather than treating any non-empty value as CI.
		{"ci explicitly false", "CI", "false", false},
		{"ci explicitly zero", "CI", "0", false},
		{"ci empty", "CI", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range CIEnvVars {
				t.Setenv(k, "")
			}
			t.Setenv(tt.key, tt.val)
			if got := inCI(); got != tt.want {
				t.Errorf("inCI() with %s=%q = %v, want %v", tt.key, tt.val, got, tt.want)
			}
		})
	}
}

func TestMilestoneSentinel(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".shmem", ".activation")

	if fired(path, MilestoneInstalled) {
		t.Fatal("fired() = true before the sentinel file exists")
	}

	record(path, MilestoneInstalled)
	if !fired(path, MilestoneInstalled) {
		t.Error("fired() = false immediately after record()")
	}

	// Milestones are independent: recording one must not mark the rest.
	for _, m := range []string{MilestoneConfigured, MilestoneImported, MilestoneFirstRead} {
		if fired(path, m) {
			t.Errorf("fired(%q) = true after recording only %q", m, MilestoneInstalled)
		}
	}

	// The funnel accumulates rather than overwriting.
	record(path, MilestoneFirstRead)
	if !fired(path, MilestoneInstalled) {
		t.Error("recording a second milestone dropped the first")
	}
	if !fired(path, MilestoneFirstRead) {
		t.Error("fired() = false for the second recorded milestone")
	}

	// A milestone must not match on prefix: "installed" is not "install".
	if fired(path, "install") {
		t.Error("fired() matched a prefix of a recorded milestone")
	}
}

func TestRecordCreatesPrivateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".shmem", ".activation")

	record(path, MilestoneInstalled)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat sentinel: %v", err)
	}
	// Consistent with the rest of shmem's on-disk state (0600 files).
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("sentinel mode = %o, want 600", perm)
	}
}

func TestDueAt(t *testing.T) {
	dir := t.TempDir()

	stamp := func(name string, age time.Duration) string {
		path := filepath.Join(dir, name)
		ts := time.Now().UTC().Add(-age).Format(time.RFC3339)
		if err := os.WriteFile(path, []byte(ts), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	if !dueAt(filepath.Join(dir, "never-sent")) {
		t.Error("dueAt = false when no heartbeat has ever been sent")
	}

	if dueAt(stamp("fresh", heartbeatInterval/2)) {
		t.Error("dueAt = true inside the interval")
	}

	if !dueAt(stamp("stale", 2*heartbeatInterval)) {
		t.Error("dueAt = false past the interval")
	}

	// A truncated or corrupted timestamp must not wedge telemetry off
	// forever — treat it the same as never having sent.
	garbage := filepath.Join(dir, "garbage")
	if err := os.WriteFile(garbage, []byte("not a timestamp"), 0600); err != nil {
		t.Fatal(err)
	}
	if !dueAt(garbage) {
		t.Error("dueAt = false on an unparseable timestamp; should treat as never sent")
	}
}

func TestActivationNoOpWithoutSegmentKey(t *testing.T) {
	// SegmentKey is empty in tests (it's an ldflag set only at release
	// build time), so Activation must return before touching the network
	// or writing a sentinel.
	if SegmentKey != "" {
		t.Skip("SegmentKey set; this test asserts the unset-key path")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range CIEnvVars {
		t.Setenv(k, "")
	}

	Activation(MilestoneInstalled)

	if _, err := os.Stat(filepath.Join(home, ".shmem", ".activation")); !os.IsNotExist(err) {
		t.Error("Activation wrote a sentinel despite no Segment key")
	}
}
