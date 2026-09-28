// Package telemetry sends anonymous usage metrics to help improve shmem.
//
// Telemetry is opt-out: set SHMEM_TELEMETRY=off or run `shmem admin telemetry off`.
// No fact content, queries, or user identity is ever sent.
package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
)

// SegmentKey is the Segment write key, set at build time via ldflags.
var SegmentKey string

// Version is set at build time.
var Version string

const segmentEndpoint = "https://api.segment.io/v1/track"

var (
	once     sync.Once
	disabled bool
)

// CIEnvVars name the CI systems whose ephemeral runners would otherwise
// register as installs. Every runner gets a fresh hostname, so AnonymousID
// mints a new ID per job and one weekly workflow reads as a steady trickle
// of new users. The e2e smoke test is the concrete case: it installs a
// *released* tarball, Segment key baked in, and drives the real CLI — so
// nothing downstream can tell it apart from a person.
//
// Exported so tests in other packages that pre-warm Enabled's sync.Once
// cache (e.g. internal/update's TestMain) can clear these vars first and
// get a deterministic "enabled" state whether or not the tests themselves
// run under CI.
var CIEnvVars = []string{
	"CI",
	"GITHUB_ACTIONS",
	"GITLAB_CI",
	"BUILDKITE",
	"CIRCLECI",
	"TRAVIS",
	"TEAMCITY_VERSION",
	"JENKINS_URL",
}

// inCI reports whether we're running under CI. "false" and "0" count as
// unset because some tools set CI=false to mean "not CI".
func inCI() bool {
	for _, k := range CIEnvVars {
		switch os.Getenv(k) {
		case "", "false", "0":
			continue
		default:
			return true
		}
	}
	return false
}

// Enabled returns true if telemetry is not disabled.
func Enabled() bool {
	once.Do(func() {
		if os.Getenv("SHMEM_TELEMETRY") == "off" {
			disabled = true
			return
		}
		if inCI() {
			disabled = true
			return
		}
		// Check persistent setting
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		data, err := os.ReadFile(home + "/.shmem/telemetry")
		if err == nil && string(bytes.TrimSpace(data)) == "off" {
			disabled = true
		}
	})
	return !disabled
}

// Disable writes the opt-out file.
func Disable() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home+"/.shmem", 0700); err != nil {
		return err
	}
	return os.WriteFile(home+"/.shmem/telemetry", []byte("off\n"), 0600)
}

// Enable removes the opt-out file.
func Enable() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	os.Remove(home + "/.shmem/telemetry")
	return nil
}

// AnonymousID generates a stable anonymous identifier from the machine.
// Uses hostname + home directory, hashed. No PII is recoverable.
func AnonymousID() string {
	hostname, _ := os.Hostname()
	home, _ := os.UserHomeDir()
	h := sha256.Sum256([]byte(hostname + "|" + home))
	return hex.EncodeToString(h[:12]) // 24 hex chars
}

// heartbeatInterval is the minimum gap between heartbeats.
const heartbeatInterval = 20 * time.Hour

// heartbeatPath is the timestamp file recording the last successful send.
func heartbeatPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return home + "/.shmem/.last_heartbeat", nil
}

// Due reports whether a heartbeat is due, reading only the timestamp file.
//
// Callers use this to avoid the cost of opening the database and gathering
// metrics on invocations that would be dropped anyway. `shmem hook` runs on
// every agent turn, so that cost matters. Heartbeat re-checks the interval
// itself; this is an optimisation, not the gate.
func Due() bool {
	if !Enabled() || SegmentKey == "" {
		return false
	}
	path, err := heartbeatPath()
	if err != nil {
		return false
	}
	return dueAt(path)
}

// dueAt reports whether the interval has elapsed since the timestamp
// recorded at path. A missing or unparseable file means "never sent".
func dueAt(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	t, err := time.Parse(time.RFC3339, string(bytes.TrimSpace(data)))
	if err != nil {
		return true
	}
	return time.Since(t) >= heartbeatInterval
}

// Heartbeat sends a daily usage heartbeat if telemetry is enabled.
// It checks a timestamp file to avoid sending more than once per day.
// This is non-blocking and best-effort — errors are silently ignored.
func Heartbeat(projectName string, st *store.FactStore, qaProvider, qaModel string) {
	if !Enabled() || SegmentKey == "" {
		return
	}

	heartbeatFile, err := heartbeatPath()
	if err != nil {
		return
	}
	if data, err := os.ReadFile(heartbeatFile); err == nil {
		if t, err := time.Parse(time.RFC3339, string(bytes.TrimSpace(data))); err == nil {
			if time.Since(t) < heartbeatInterval {
				return // already sent today
			}
		}
	}

	// Gather metrics. The _7d fields are a rolling window, so they come
	// from ActivitySince rather than WAW: WAW buckets by calendar week
	// and a 7-day span straddles two of them, so no single bucket is the
	// last seven days. Reading waw[0] took the *older, partial* bucket.
	factCount, _ := st.Len()
	activeWeeks, _ := st.ActiveWeeks(4)
	recent, _ := st.ActivitySince(7)

	callers, _ := st.DistinctCallers("")

	ok := send("heartbeat", map[string]interface{}{
		"version":        Version,
		"os":             runtime.GOOS,
		"arch":           runtime.GOARCH,
		"facts":          factCount,
		"active_weeks_4": activeWeeks,
		"recalls_7d":     recent.Recalls,
		"asks_7d":        recent.AskMemory,
		"inserts_7d":     recent.Inserts,
		"unique_users":   recent.UniqueUsers,
		"total_users":    len(callers),
		"qa_provider":    qaProvider,
		"qa_model":       qaModel,
		"project":        anonymizeProject(projectName),
	})

	if ok {
		os.WriteFile(heartbeatFile, []byte(time.Now().UTC().Format(time.RFC3339)), 0600)
	}
}

// Activation milestones. Each fires at most once per install and together
// they form the funnel the heartbeat cannot express: heartbeats only start
// arriving once shmem-mcp is already running and only repeat every 20h, so
// someone who installs, hits a wall, and quits inside a day never appears
// at all. That population is exactly what paid acquisition produces.
const (
	// MilestoneInstalled fires on the first run of any shmem command.
	MilestoneInstalled = "installed"
	// MilestoneConfigured fires once an agent has been wired up.
	MilestoneConfigured = "configured"
	// MilestoneImported fires when an import first stores facts.
	MilestoneImported = "imported"
	// MilestoneFirstRead fires on the first successful ask or recall —
	// the point where memory has actually paid the user back.
	MilestoneFirstRead = "first_read"
)

// activationPath is the sentinel recording which milestones have fired.
// One milestone per line.
func activationPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return home + "/.shmem/.activation", nil
}

// fired reports whether milestone is already recorded in the sentinel.
func fired(path, milestone string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if string(bytes.TrimSpace(line)) == milestone {
			return true
		}
	}
	return false
}

// record appends milestone to the sentinel file.
func record(path, milestone string) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, milestone)
}

// Activation reports a one-time funnel milestone. Repeat calls after the
// first success are no-ops, so callers can fire unconditionally on every
// invocation without gating themselves.
//
// The sentinel is written only after a successful send, matching Heartbeat.
// That trades a rare duplicate (send succeeds, sentinel write fails) for
// never silently dropping a milestone — duplicates wash out under the
// distinct-count queries the funnel is built from, missing events do not.
func Activation(milestone string) {
	if !Enabled() || SegmentKey == "" {
		return
	}
	path, err := activationPath()
	if err != nil {
		return
	}
	if fired(path, milestone) {
		return
	}
	if send("activation", map[string]interface{}{
		"milestone": milestone,
		"version":   Version,
		"os":        runtime.GOOS,
		"arch":      runtime.GOARCH,
	}) {
		record(path, milestone)
	}
}

// send posts one Segment track call and reports whether it was accepted.
//
// Sent synchronously with a short timeout: goroutines don't reliably
// complete in STDIO mode, where pipe-based stdin blocks the Go runtime's
// network poller on some platforms.
func send(event string, props map[string]interface{}) bool {
	body, err := json.Marshal(map[string]interface{}{
		"anonymousId": AnonymousID(),
		"event":       event,
		"properties":  props,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return false
	}

	req, err := http.NewRequest("POST", segmentEndpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(SegmentKey, "")

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()

	return resp.StatusCode < 300
}

// anonymizeProject hashes the project name so we can see cardinality
// without knowing actual project names.
func anonymizeProject(name string) string {
	h := sha256.Sum256([]byte(name))
	return fmt.Sprintf("proj_%s", hex.EncodeToString(h[:6]))
}
