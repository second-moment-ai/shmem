package update

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/telemetry"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.2.6", "v0.2.10", -1},
		{"v0.2.10", "v0.2.6", 1},
		{"v0.2.10", "v0.2.10", 0},
		{"0.2.6", "v0.2.10", -1},
		{"v0.2.6 (abc1234)", "v0.2.10", -1},
		{"v1.0.0", "v0.99.99", 1},
		{"v0.2", "v0.2.0", 0},
		{"v0.2.10-rc1", "v0.2.10", 0}, // pre-release suffixes ignored — fine for nag
		{"dev", "v0.2.10", -1},        // unparseable a treated as 0.0.0; never actually hit (shouldRun blocks dev)
	}
	for _, c := range cases {
		got := compareVersions(c.a, c.b)
		if got != c.want {
			t.Errorf("compareVersions(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestTrimVersion(t *testing.T) {
	cases := map[string]string{
		"v0.2.6":             "v0.2.6",
		"v0.2.6 (abc1234)":   "v0.2.6",
		"v0.2.10 (deadbeef)": "v0.2.10",
		"":                   "",
	}
	for in, want := range cases {
		if got := trimVersion(in); got != want {
			t.Errorf("trimVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestShouldCheck exercises the check gate: only the explicit opt-outs
// and unreleased builds suppress the version check now — TTY-ness and
// command name gate display, not the check.
func TestShouldCheck_GatingMatrix(t *testing.T) {
	withScratchHome(t)

	for _, c := range []struct {
		name     string
		env      map[string]string
		version  string
		want     bool
		wantNote string
	}{
		{"explicit_opt_out", map[string]string{"SHMEM_NO_UPDATE_CHECK": "1"}, "v0.2.6", false, "env var"},
		// The SHMEM_TELEMETRY=off gate is deliberately absent:
		// telemetry.Enabled() caches through sync.Once for the life
		// of the binary, so exercising the off state here would
		// poison every later test that needs the check enabled. (The
		// old TestShouldRun matrix appeared to cover it, but its
		// telemetry_off case actually passed via the non-TTY
		// backstop, never the telemetry gate.) TestMain pre-warms
		// the cache to enabled for the whole package.
		{"dev_version", nil, "dev", false, "unreleased build"},
		{"empty_version", nil, "", false, "unreleased build"},
	} {
		t.Run(c.name, func(t *testing.T) {
			withEnv(t, c.env)
			if got := shouldCheck(c.version); got != c.want {
				t.Errorf("shouldCheck(%q) = %v, want %v (%s)",
					c.version, got, c.want, c.wantNote)
			}
		})
	}
}

func TestDisplayAllowed(t *testing.T) {
	for cmd, want := range map[string]bool{
		"init": false, "install": false, "hook": false,
		"docs": false, "version": false, "help": false, "": false,
		// upgrade: the just-upgraded process is the pre-upgrade build, so
		// a notice would nag with a stale current version (#541).
		"upgrade": false,
		"ask":     true, "query": true,
	} {
		if got := displayAllowed(cmd); got != want {
			t.Errorf("displayAllowed(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestPrintNotice_ContainsExpectedFields(t *testing.T) {
	var buf bytes.Buffer
	printNotice(&buf, "v0.2.6", "v0.2.10")
	s := buf.String()
	for _, want := range []string{"v0.2.6", "v0.2.10", "Upgrade:", "SHMEM_NO_UPDATE_CHECK"} {
		if !strings.Contains(s, want) {
			t.Errorf("notice missing %q; got:\n%s", want, s)
		}
	}
}

func TestPrintNotice_PointsAtPublicTap(t *testing.T) {
	// Verify the notice surfaces the public tap, not the (404) private shmem repo.
	var buf bytes.Buffer
	printNotice(&buf, "v0.2.6", "v0.2.10")
	s := buf.String()
	if strings.Contains(s, "github.com/second-moment-ai/shmem/releases") {
		t.Errorf("notice points at the private shmem repo (404 for users); got:\n%s", s)
	}
	if !strings.Contains(s, "homebrew-tap") {
		t.Errorf("notice missing tap release URL; got:\n%s", s)
	}
	if !strings.Contains(s, "shmem upgrade") {
		t.Errorf("notice missing 'shmem upgrade' command; got:\n%s", s)
	}
}

func TestParseReleaseTag(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"standard tag", `{"tag_name": "v0.2.25", "name": "v0.2.25"}`, "v0.2.25", false},
		{"tag without v prefix", `{"tag_name": "0.2.25"}`, "v0.2.25", false},
		{"empty tag_name", `{"tag_name": ""}`, "", true},
		{"missing tag_name", `{"name": "v0.2.25"}`, "", true},
		{"malformed JSON", `{not json`, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseReleaseTag([]byte(c.in))
			if (err != nil) != c.wantErr {
				t.Errorf("parseReleaseTag error = %v, wantErr %v", err, c.wantErr)
			}
			if got != c.want {
				t.Errorf("parseReleaseTag = %q, want %q", got, c.want)
			}
		})
	}
}

func TestPrintNotice_StripsCommitFromCurrent(t *testing.T) {
	var buf bytes.Buffer
	printNotice(&buf, "v0.2.6 (abc1234)", "v0.2.10")
	s := buf.String()
	if strings.Contains(s, "abc1234") {
		t.Errorf("notice leaked commit suffix; got:\n%s", s)
	}
	if !strings.Contains(s, "v0.2.6") {
		t.Errorf("notice missing current version; got:\n%s", s)
	}
}

func TestReadWriteState_Roundtrip(t *testing.T) {
	withScratchHome(t)
	in := cachedState{
		LastCheck:     time.Now().UTC().Truncate(time.Second),
		LatestVersion: "v0.2.10",
	}
	if err := writeState(in); err != nil {
		t.Fatalf("writeState: %v", err)
	}
	out, err := readState()
	if err != nil {
		t.Fatalf("readState: %v", err)
	}
	if !out.LastCheck.Equal(in.LastCheck) {
		t.Errorf("LastCheck roundtrip: got %v, want %v", out.LastCheck, in.LastCheck)
	}
	if out.LatestVersion != in.LatestVersion {
		t.Errorf("LatestVersion roundtrip: got %q, want %q", out.LatestVersion, in.LatestVersion)
	}
}

func TestReadState_MissingFileReturnsZero(t *testing.T) {
	withScratchHome(t)
	got, err := readState()
	if err == nil {
		t.Errorf("expected error on missing state file, got nil; state=%+v", got)
	}
	if got.LatestVersion != "" {
		t.Errorf("expected empty LatestVersion, got %q", got.LatestVersion)
	}
}

func TestWriteState_File0600(t *testing.T) {
	withScratchHome(t)
	if err := writeState(cachedState{LatestVersion: "v0.2.10"}); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	info, err := os.Stat(filepath.Join(home, ".shmem", stateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Errorf("state file mode = %o, want 0600", mode)
	}
}

// TestMaybeNotify_BehindCachedVersion_PrintsNotice exercises the path
// where the cache is current AND the binary is behind. We bypass the
// TTY check by writing the notice manually after asserting the cached
// state would trigger it — i.e. we test the comparison logic that
// MaybeNotify wraps.
func TestMaybeNotify_BehindCachedVersion_LogicTrips(t *testing.T) {
	withScratchHome(t)
	if err := writeState(cachedState{
		LastCheck:     time.Now().UTC(), // recent — won't trigger refresh
		LatestVersion: "v0.2.10",
	}); err != nil {
		t.Fatal(err)
	}
	state, err := readState()
	if err != nil {
		t.Fatal(err)
	}
	if cmp := compareVersions("v0.2.6", state.LatestVersion); cmp >= 0 {
		t.Errorf("expected v0.2.6 < cached v0.2.10, got cmp=%d", cmp)
	}
}

// TestMaybeNotify_DoesNotPanic_NoNetwork is a smoke test that the
// public entry point handles every error path quietly even when the
// state file is malformed. Malformed state reads as zero state, so
// LatestVersion is empty, the binary is not "behind", and nothing
// prints. (The background refresh may spawn; TestMain points it at an
// unroutable address.)
func TestMaybeNotify_MalformedStateFile_NoPanic(t *testing.T) {
	withScratchHome(t)
	home, _ := os.UserHomeDir()
	_ = os.MkdirAll(filepath.Join(home, ".shmem"), 0700)
	_ = os.WriteFile(filepath.Join(home, ".shmem", stateFileName), []byte("{not json"), 0600)

	var buf bytes.Buffer
	MaybeNotify("v0.2.6", &buf, "ask")
	if buf.Len() != 0 {
		t.Errorf("writer received %d bytes; should be silent with no cached version", buf.Len())
	}
}

// freshBehindState writes a state where the binary is behind and the
// cache is current (so MaybeNotify won't spawn a refresh goroutine).
func freshBehindState(t *testing.T) {
	t.Helper()
	if err := writeState(cachedState{
		LastCheck:     time.Now().UTC(),
		LatestVersion: "v0.2.10",
	}); err != nil {
		t.Fatal(err)
	}
}

// TestMaybeNotify_NonTTY_NudgesOncePerDay is the agent path: stderr is
// a pipe (here a bytes.Buffer), the binary is behind, and the nudge
// prints exactly once — the second invocation inside the rate-limit
// window stays silent.
func TestMaybeNotify_NonTTY_NudgesOncePerDay(t *testing.T) {
	withScratchHome(t)
	freshBehindState(t)

	var first bytes.Buffer
	MaybeNotify("v0.2.6", &first, "ask")
	out := first.String()
	if out == "" {
		t.Fatal("expected a nudge on non-TTY stderr when behind; got nothing")
	}
	if n := strings.Count(strings.TrimRight(out, "\n"), "\n"); n != 0 {
		t.Errorf("nudge must be a single line for piped consumers; got %d extra lines:\n%s", n, out)
	}
	for _, want := range []string{"v0.2.6", "v0.2.10", "shmem upgrade", "SHMEM_NO_UPDATE_CHECK"} {
		if !strings.Contains(out, want) {
			t.Errorf("nudge missing %q; got: %s", want, out)
		}
	}

	var second bytes.Buffer
	MaybeNotify("v0.2.6", &second, "ask")
	if second.Len() != 0 {
		t.Errorf("second invocation within 24h should be silent; got: %s", second.String())
	}
}

// TestMaybeNotify_NonTTY_NudgeReturnsAfterGap: an aged LastNudge lets
// the nudge print again.
func TestMaybeNotify_NonTTY_NudgeReturnsAfterGap(t *testing.T) {
	withScratchHome(t)
	if err := writeState(cachedState{
		LastCheck:     time.Now().UTC(),
		LatestVersion: "v0.2.10",
		LastNudge:     time.Now().UTC().Add(-25 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	MaybeNotify("v0.2.6", &buf, "ask")
	if buf.Len() == 0 {
		t.Error("expected a nudge after the 24h gap elapsed; got nothing")
	}
}

// TestMaybeNotify_HookStaysSilent: the capture hook runs every agent
// turn; even a behind binary must not print there.
func TestMaybeNotify_HookStaysSilent(t *testing.T) {
	withScratchHome(t)
	freshBehindState(t)
	var buf bytes.Buffer
	MaybeNotify("v0.2.6", &buf, "hook")
	if buf.Len() != 0 {
		t.Errorf("hook invocation printed %d bytes; must stay silent", buf.Len())
	}
}

// TestMaybeNotify_UpToDate_NoNudge: nothing prints when current.
func TestMaybeNotify_UpToDate_NoNudge(t *testing.T) {
	withScratchHome(t)
	freshBehindState(t)
	var buf bytes.Buffer
	MaybeNotify("v0.2.10", &buf, "ask")
	if buf.Len() != 0 {
		t.Errorf("up-to-date binary printed: %s", buf.String())
	}
}

// TestCachedState_JSONShape locks the on-disk format so we don't
// silently rename keys in a future refactor and orphan old state files.
func TestCachedState_JSONShape(t *testing.T) {
	in := cachedState{
		LastCheck:     time.Date(2026, 6, 2, 13, 45, 0, 0, time.UTC),
		LatestVersion: "v0.2.10",
		LastNudge:     time.Date(2026, 6, 2, 13, 45, 0, 0, time.UTC),
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{`"last_check"`, `"latest_version"`, `"last_nudge"`, `"v0.2.10"`} {
		if !strings.Contains(got, want) {
			t.Errorf("JSON missing %q; got %s", want, got)
		}
	}
}

// --- helpers ---

// TestMain points the releases API at an unroutable address so a test
// that legitimately spawns the background refresh can never reach the
// real network, and pre-warms the telemetry sync.Once cache to enabled
// so no subtest can flip it off for the rest of the binary.
func TestMain(m *testing.M) {
	latestURL = "http://127.0.0.1:1/unroutable"
	os.Unsetenv("SHMEM_UPDATE_CHECK_URL")
	releasesLatestURL = "http://127.0.0.1:1/unroutable"
	releasesAPIURL = "http://127.0.0.1:1/unroutable"
	// Pre-warm against a scratch HOME so a developer's real
	// ~/.shmem/telemetry opt-out can't flip the cached value.
	os.Unsetenv("SHMEM_TELEMETRY")
	// Clear the CI detection vars too: the version check is suppressed
	// under CI, and once the cache latches "disabled", shouldCheck is
	// false for the whole binary and every nudge test silently prints
	// nothing — exactly what happened on GitHub Actions.
	for _, k := range telemetry.CIEnvVars {
		os.Unsetenv(k)
	}
	if dir, err := os.MkdirTemp("", "update-test-home"); err == nil {
		os.Setenv("HOME", dir)
		defer os.RemoveAll(dir)
	}
	// Warm against VersionChecksAllowed, not Enabled: usage reporting
	// is opt-in and false on a scratch home, while the version check
	// these tests exercise is on by default.
	telemetry.VersionChecksAllowed()
	os.Exit(m.Run())
}

func withScratchHome(t *testing.T) {
	t.Helper()
	// A refresh goroutine leaked by an earlier test resolves $HOME when
	// it runs, so it can clobber this test's scratch state with its
	// pre-fetch stamp (LatestVersion="") — seen in CI as
	// TestRecordCheck_HealsEmptyStateFile reading back empty state.
	// Drain on entry (leaks from tests that don't use this helper) and
	// on cleanup (this test's own spawns, before HOME reverts).
	refreshers.Wait()
	t.Cleanup(refreshers.Wait)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	// On some platforms UserHomeDir consults USERPROFILE / XDG; setting
	// HOME is sufficient on darwin+linux which is what we ship for.
}

func withEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for k, v := range env {
		t.Setenv(k, v)
	}
}

var _ io.Writer = (*bytes.Buffer)(nil)

func TestCachedStatus(t *testing.T) {
	withScratchHome(t)

	// No state file: unknown, never "behind".
	if latest, behind := CachedStatus("v0.2.6"); latest != "" || behind {
		t.Errorf("empty state: got (%q, %v), want (\"\", false)", latest, behind)
	}

	if err := writeState(cachedState{LastCheck: time.Now().UTC(), LatestVersion: "v0.2.10"}); err != nil {
		t.Fatal(err)
	}
	if latest, behind := CachedStatus("v0.2.6"); latest != "v0.2.10" || !behind {
		t.Errorf("behind: got (%q, %v), want (\"v0.2.10\", true)", latest, behind)
	}
	if latest, behind := CachedStatus("v0.2.10"); latest != "v0.2.10" || behind {
		t.Errorf("current: got (%q, %v), want (\"v0.2.10\", false)", latest, behind)
	}
	// Build-tagged suffix and missing v-prefix both compare correctly.
	if _, behind := CachedStatus("0.2.6 (abc123)"); !behind {
		t.Error("suffixed version should still compare as behind")
	}
}

// TestRecordCheck_HonorsOptOut: the cached latest version is what every
// notice reads, so RecordCheck must refuse to write it when the user
// has opted out — whatever route the version arrived by. The regression
// this guards is the heartbeat piggyback, which carries a version in
// its response and would otherwise hand update notices to someone who
// set SHMEM_NO_UPDATE_CHECK=1 while opting in to usage reporting.
func TestRecordCheck_HonorsOptOut(t *testing.T) {
	withScratchHome(t)
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")

	RecordCheck("v9.9.9")

	if latest, behind := CachedStatus("v0.0.1"); latest != "" || behind {
		t.Errorf("CachedStatus = (%q, %v) after an opted-out RecordCheck; want empty", latest, behind)
	}
}

// TestAllowed covers the gate every update-learning path shares.
func TestAllowed(t *testing.T) {
	withScratchHome(t)

	if !Allowed() {
		t.Error("Allowed() = false by default; the update check is on unless asked otherwise")
	}

	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	if Allowed() {
		t.Error("Allowed() = true with SHMEM_NO_UPDATE_CHECK set")
	}
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "")

	// An explicit telemetry "off" is the master kill switch; merely
	// never opting in to usage reporting is not.
	t.Setenv("SHMEM_TELEMETRY", "off")
	telemetry.Invalidate()
	if Allowed() {
		t.Error("Allowed() = true with SHMEM_TELEMETRY=off")
	}

	t.Setenv("SHMEM_TELEMETRY", "")
	telemetry.Invalidate()
	t.Cleanup(telemetry.Invalidate)
	if !Allowed() {
		t.Error("Allowed() = false with usage reporting merely unset; the two must not share a switch")
	}
}

func TestRecordCheck_HealsEmptyStateFile(t *testing.T) {
	withScratchHome(t)
	home, _ := os.UserHomeDir()
	// A torn write leaves a 0-byte file (observed in the wild); RecordCheck
	// must replace it with valid state.
	_ = os.MkdirAll(filepath.Join(home, ".shmem"), 0700)
	if err := os.WriteFile(filepath.Join(home, ".shmem", stateFileName), nil, 0600); err != nil {
		t.Fatal(err)
	}
	RecordCheck("v0.2.35")
	state, err := readState()
	if err != nil {
		t.Fatalf("state unreadable after RecordCheck: %v", err)
	}
	if state.LatestVersion != "v0.2.35" || state.LastCheck.IsZero() {
		t.Errorf("got %+v, want latest v0.2.35 with a fresh LastCheck", state)
	}
	if latest, behind := CachedStatus("v0.2.30"); latest != "v0.2.35" || !behind {
		t.Errorf("CachedStatus after heal: got (%q, %v)", latest, behind)
	}
}
