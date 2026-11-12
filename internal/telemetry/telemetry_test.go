package telemetry

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// scratchHome points HOME at an empty directory with no telemetry
// setting and no CI vars, and drops the cached resolution so the test
// gets the state it asked for rather than whatever an earlier test (or
// the developer's own ~/.shmem) latched.
func scratchHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_TELEMETRY", "")
	for _, k := range CIEnvVars {
		t.Setenv(k, "")
	}
	Invalidate()
	t.Cleanup(Invalidate)
	return home
}

func TestActivationNoOpUntilOptIn(t *testing.T) {
	// Usage reporting is opt-in, so on a machine that has never
	// answered, Activation must return before touching the network or
	// writing a sentinel.
	home := scratchHome(t)

	Activation(MilestoneInstalled)

	if _, err := os.Stat(filepath.Join(home, ".shmem", ".activation")); !os.IsNotExist(err) {
		t.Error("Activation wrote a sentinel without an opt-in")
	}
}

// TestDefaultsAreOptIn pins the thing the whole design rests on: a
// machine that has never answered sends no usage data, and still gets
// its update check. If this test ever goes red, the default flipped.
func TestDefaultsAreOptIn(t *testing.T) {
	scratchHome(t)

	if Enabled() {
		t.Error("Enabled() = true with no setting; usage reporting must be opt-in")
	}
	if Chosen() {
		t.Error("Chosen() = true with no setting")
	}
	if !VersionChecksAllowed() {
		t.Error("VersionChecksAllowed() = false with no setting; the update check is on by default")
	}
	if Due() {
		t.Error("Due() = true with no setting; nothing should be due before an opt-in")
	}
}

func TestEnableDisableRoundTrip(t *testing.T) {
	home := scratchHome(t)

	if err := Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !Enabled() {
		t.Error("Enabled() = false immediately after Enable(); the cached resolution did not invalidate")
	}
	if !Chosen() || !VersionChecksAllowed() {
		t.Error("after Enable(): want chosen and version checks allowed")
	}

	// "off" is the master kill switch: it takes the update check with
	// it, which "never answered" deliberately does not.
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if Enabled() {
		t.Error("Enabled() = true after Disable()")
	}
	if VersionChecksAllowed() {
		t.Error("VersionChecksAllowed() = true after an explicit Disable(); off means off")
	}

	data, err := os.ReadFile(filepath.Join(home, ".shmem", "telemetry"))
	if err != nil {
		t.Fatalf("reading setting file: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "off" {
		t.Errorf("setting file = %q, want %q", got, "off")
	}
}

func TestEnvOverridesPersistentSetting(t *testing.T) {
	scratchHome(t)
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}

	t.Setenv("SHMEM_TELEMETRY", "on")
	Invalidate()
	if !Enabled() {
		t.Error("SHMEM_TELEMETRY=on did not override a persisted off")
	}

	t.Setenv("SHMEM_TELEMETRY", "OFF") // case-insensitive
	Invalidate()
	if Enabled() || VersionChecksAllowed() {
		t.Error("SHMEM_TELEMETRY=OFF was not honored")
	}
}

func TestCIDisablesBothEvenWhenOptedIn(t *testing.T) {
	scratchHome(t)
	if err := Enable(); err != nil {
		t.Fatalf("Enable: %v", err)
	}

	t.Setenv("GITHUB_ACTIONS", "true")
	Invalidate()

	if Enabled() {
		t.Error("Enabled() = true under CI; ephemeral runners must not register as installs")
	}
	if VersionChecksAllowed() {
		t.Error("VersionChecksAllowed() = true under CI; the nudge would fire on every job")
	}
}

func TestEndpointOverride(t *testing.T) {
	if got := Endpoint(); got != defaultEndpoint {
		t.Errorf("Endpoint() = %q, want the first-party default %q", got, defaultEndpoint)
	}
	if !strings.HasPrefix(defaultEndpoint, "https://shmem.secondmoment.ai/") {
		t.Errorf("default endpoint %q is not first-party", defaultEndpoint)
	}

	t.Setenv("SHMEM_TELEMETRY_URL", "http://collector.internal/v1/ping")
	if got := Endpoint(); got != "http://collector.internal/v1/ping" {
		t.Errorf("Endpoint() = %q, want the override", got)
	}
}

// TestSendReturnsLatest covers the piggyback: an opted-in client learns
// about a new release from the heartbeat response, so it makes one
// network call a day rather than two.
func TestSendReturnsLatest(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"latest":"v9.9.9"}`)
	}))
	defer srv.Close()

	scratchHome(t)
	t.Setenv("SHMEM_TELEMETRY_URL", srv.URL)

	ok, latest := send("activation", map[string]interface{}{"milestone": MilestoneInstalled})
	if !ok {
		t.Fatal("send reported failure against a 200 collector")
	}
	if latest != "v9.9.9" {
		t.Errorf("latest = %q, want v9.9.9", latest)
	}

	var payload struct {
		AnonymousID string `json:"anonymousId"`
		Event       string `json:"event"`
	}
	if err := json.Unmarshal(gotBody, &payload); err != nil {
		t.Fatalf("collector received invalid JSON: %v", err)
	}
	if payload.Event != "activation" {
		t.Errorf("event = %q, want activation", payload.Event)
	}
	if payload.AnonymousID == "" {
		t.Error("anonymousId was empty")
	}
}

// TestSendToleratesSilentCollector pins that the version answer is a
// courtesy, not a contract — a collector that says nothing useful has
// still accepted the report.
func TestSendToleratesSilentCollector(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	scratchHome(t)
	t.Setenv("SHMEM_TELEMETRY_URL", srv.URL)

	ok, latest := send("activation", map[string]interface{}{})
	if !ok {
		t.Error("send reported failure against an empty 200")
	}
	if latest != "" {
		t.Errorf("latest = %q, want empty", latest)
	}
}

func TestDeclineStopsAskingButKeepsTheUpdateCheck(t *testing.T) {
	scratchHome(t)
	if Chosen() {
		t.Fatal("Chosen() = true with no setting")
	}
	if err := Decline(); err != nil {
		t.Fatal(err)
	}
	if !Chosen() || Enabled() || !VersionChecksAllowed() {
		t.Fatalf("after Decline: Chosen=%v Enabled=%v VersionChecksAllowed=%v, want true false true",
			Chosen(), Enabled(), VersionChecksAllowed())
	}
}

func TestClaimAgentOfferOncePerMachine(t *testing.T) {
	scratchHome(t)
	if !ClaimAgentOffer() {
		t.Fatal("first ClaimAgentOffer() = false, want true")
	}
	if ClaimAgentOffer() {
		t.Fatal("second ClaimAgentOffer() = true, want false")
	}
}

func TestClaimAgentOfferNotAfterAnAnswer(t *testing.T) {
	scratchHome(t)
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if ClaimAgentOffer() {
		t.Fatal("ClaimAgentOffer() = true after the user answered")
	}
}

func TestDeclineKeepsAnExplicitOff(t *testing.T) {
	scratchHome(t)
	if err := Disable(); err != nil {
		t.Fatal(err)
	}
	if err := Decline(); err != nil {
		t.Fatal(err)
	}
	if VersionChecksAllowed() {
		t.Fatal("Decline after Disable turned the update check back on")
	}
}

// An answer written by another process (a terminal `shmem ask`) reaches
// a process that cached the unanswered state earlier, such as a
// long-running MCP server.
func TestClaimAgentOfferSeesAnAnswerFromAnotherProcess(t *testing.T) {
	home := scratchHome(t)
	if Chosen() {
		t.Fatal("Chosen() = true with no setting")
	}
	if err := os.MkdirAll(filepath.Join(home, ".shmem"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".shmem", "telemetry"), []byte("declined\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ClaimAgentOffer() {
		t.Fatal("ClaimAgentOffer() = true after the user answered in another process")
	}
}
