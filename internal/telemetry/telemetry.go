// Package telemetry sends anonymous usage metrics to help improve shmem.
//
// Usage reporting is opt-IN. Nothing is sent until you turn it on with
// `shmem admin telemetry on` or SHMEM_TELEMETRY=on. No fact content,
// queries, or user identity is ever sent.
//
// Two things are deliberately separate here, because they carry very
// different information:
//
//   - The usage heartbeat below carries a stable machine-derived ID and
//     aggregate statistics about your store. That is a real disclosure,
//     so it is off until you ask for it.
//   - The once-a-day update check (internal/update) carries no
//     identifier at all — it reads a version number, from shmem's own
//     host or GitHub, sending only a User-Agent of shmem version, OS
//     and arch. The hosted service counts those requests at the edge as
//     a rough measure of active installs (see internal/update).
//     It is on by default, and VersionChecksAllowed gates it. Setting
//     SHMEM_TELEMETRY=off turns off both: we read that as "no network
//     calls of any kind".
//
// Everything that is sent goes to shmem.secondmoment.ai, the same host
// shmem already syncs with. There is no third-party analytics vendor in
// the path and no build-time key, so a binary built from this source
// behaves exactly like the one we release.
package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/store"
)

// Version is set at build time.
var Version string

// defaultEndpoint is the first-party collector. It replaced a
// third-party analytics endpoint whose write key had to be injected at
// release time, which meant a release build phoned home and a build
// from this source did not — an asymmetry nobody auditing the tree
// could have explained from the tree.
const defaultEndpoint = "https://shmem.secondmoment.ai/v1/ping"

// Endpoint returns the collector URL. SHMEM_TELEMETRY_URL overrides it,
// so an organization can point shmem at a collector of its own (or at a
// black hole) without patching the binary.
func Endpoint() string {
	if u := strings.TrimSpace(os.Getenv("SHMEM_TELEMETRY_URL")); u != "" {
		return u
	}
	return defaultEndpoint
}

// settingPath is the persistent setting written by Enable, Decline and
// Disable. Absent means "never chose", which reads as off for usage
// reporting and on for the update check.
func settingPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".shmem", "telemetry"), nil
}

// choice is the resolved three-way setting.
type choice int

const (
	// choiceUnset means the user has never answered. Usage reporting
	// stays off; the update check runs.
	choiceUnset choice = iota
	choiceOn
	choiceOff
	// choiceDeclined is a "no" to the opt-in question: usage reporting
	// stays off and the update check runs, as when unset, but the user
	// isn't asked again.
	choiceDeclined
)

var (
	mu       sync.Mutex
	loaded   bool
	resolved choice
	ciRun    bool
)

// CIEnvVars name the CI systems whose ephemeral runners would otherwise
// register as installs. Every runner gets a fresh hostname, so AnonymousID
// mints a new ID per job and one weekly workflow reads as a steady trickle
// of new users. The e2e smoke test is the concrete case: it installs a
// *released* tarball and drives the real CLI, so nothing downstream can
// tell it apart from a person.
//
// Exported so tests in other packages that pre-warm the resolved-setting
// cache (e.g. internal/update's TestMain) can clear these vars first and
// get a deterministic state whether or not the tests themselves run
// under CI.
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

// current reads the environment and the persistent setting, caching the
// result. The cache is what keeps `shmem hook` — which runs on every
// agent turn — from stat-ing the home directory repeatedly; Invalidate
// drops it when the setting is written during this same process.
func current() (choice, bool) {
	mu.Lock()
	defer mu.Unlock()
	if !loaded {
		resolved, ciRun = readSetting(), inCI()
		loaded = true
	}
	return resolved, ciRun
}

// Invalidate drops the cached setting so the next read picks up a
// change made during this process. Enable and Disable call it: `shmem
// ask` puts the opt-in question and then fires a milestone, and without
// this the answer would not take effect until the next command.
func Invalidate() {
	mu.Lock()
	loaded = false
	mu.Unlock()
}

func readSetting() choice {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SHMEM_TELEMETRY"))) {
	case "off":
		return choiceOff
	case "on":
		return choiceOn
	}
	path, err := settingPath()
	if err != nil {
		return choiceUnset
	}
	config.RecordRead(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return choiceUnset
	}
	switch string(bytes.TrimSpace(data)) {
	case "off":
		return choiceOff
	case "on":
		return choiceOn
	case "declined":
		return choiceDeclined
	}
	return choiceUnset
}

// Enabled reports whether usage reporting may send. It is false unless
// the user explicitly turned it on, and always false under CI.
func Enabled() bool {
	c, ci := current()
	return c == choiceOn && !ci
}

// Chosen reports whether the user has answered the opt-in question
// either way. Callers use it to decide whether to offer; nobody should
// be asked twice.
func Chosen() bool {
	c, _ := current()
	return c != choiceUnset
}

// VersionChecksAllowed reports whether the once-a-day update check may
// run. On by default — it sends no identifier and answers a question
// the user benefits from — and off only when the user explicitly chose
// "off", which we take to mean no network calls at all. Also off under
// CI, where the per-runner state file makes the notice fire on every
// single job.
func VersionChecksAllowed() bool {
	c, ci := current()
	return c != choiceOff && !ci
}

// Disable records an explicit "off". This also suppresses the update
// check; see VersionChecksAllowed.
func Disable() error { return writeSetting("off") }

// Enable records an explicit "on", turning usage reporting on.
func Enable() error { return writeSetting("on") }

// Decline records a "no" to the opt-in question. Unlike Disable it
// leaves the update check on: declining to report usage is not asking
// for no network calls at all. It never replaces an explicit "off":
// that already says no, and more, and an agent relaying a "no" must not
// turn the update check back on.
func Decline() error {
	Invalidate()
	if c, _ := current(); c == choiceOff {
		return nil
	}
	return writeSetting("declined")
}

// offeredPath marks that an agent has been asked to put the opt-in
// question to its user, so no other session is asked to.
func offeredPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".shmem", ".telemetry_offered"), nil
}

// ClaimAgentOffer reports whether an agent should offer usage reporting
// to its user now: the user hasn't answered, and no agent has been asked
// to offer before. It records the offer, so it is true at most once per
// machine. A user the agent never asks is never opted in; `shmem ask` in
// a terminal still puts the question.
func ClaimAgentOffer() bool {
	// A long-running MCP server would otherwise see the setting it
	// cached at start, and miss an answer given since in a terminal.
	Invalidate()
	if Chosen() {
		return false
	}
	path, err := offeredPath()
	if err != nil {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	_, _ = f.WriteString(time.Now().UTC().Format(time.RFC3339) + "\n")
	return f.Close() == nil
}

func writeSetting(v string) error {
	path, err := settingPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(v+"\n"), 0600); err != nil {
		return err
	}
	Invalidate()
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
	if !Enabled() {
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

// Heartbeat sends a daily usage heartbeat if usage reporting is on.
// It checks a timestamp file to avoid sending more than once per day.
// This is best-effort — errors are silently ignored.
//
// It returns the latest released version if the collector volunteered
// one, so an opted-in machine learns about a new release from the same
// request rather than making a second call to GitHub. Callers pass a
// non-empty result to update.RecordCheck. (This package cannot call
// that itself: internal/update imports this one.)
func Heartbeat(projectName string, st *store.FactStore, qaProvider, qaModel string) (latest string) {
	if !Enabled() {
		return ""
	}

	heartbeatFile, err := heartbeatPath()
	if err != nil {
		return ""
	}
	if data, err := os.ReadFile(heartbeatFile); err == nil {
		if t, err := time.Parse(time.RFC3339, string(bytes.TrimSpace(data))); err == nil {
			if time.Since(t) < heartbeatInterval {
				return "" // already sent today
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

	ok, latest := send("heartbeat", map[string]interface{}{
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
	return latest
}

// Activation milestones. Each fires at most once per install and together
// they form the funnel the heartbeat cannot express: heartbeats only start
// arriving once shmem-mcp is already running and only repeat every 20h, so
// someone who installs, hits a wall, and quits inside a day never appears
// at all.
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
	if !Enabled() {
		return
	}
	path, err := activationPath()
	if err != nil {
		return
	}
	if fired(path, milestone) {
		return
	}
	if ok, _ := send("activation", map[string]interface{}{
		"milestone": milestone,
		"version":   Version,
		"os":        runtime.GOOS,
		"arch":      runtime.GOARCH,
	}); ok {
		record(path, milestone)
	}
}

// send posts one event and reports whether it was accepted, along with
// the latest released version if the response carried one.
//
// Sent synchronously with a short timeout: goroutines don't reliably
// complete in STDIO mode, where pipe-based stdin blocks the Go runtime's
// network poller on some platforms.
func send(event string, props map[string]interface{}) (ok bool, latest string) {
	body, err := json.Marshal(map[string]interface{}{
		"anonymousId": AnonymousID(),
		"event":       event,
		"properties":  props,
		"timestamp":   time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return false, ""
	}

	req, err := http.NewRequest("POST", Endpoint(), bytes.NewReader(body))
	if err != nil {
		return false, ""
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "shmem/"+Version)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return false, ""
	}

	// The response is a courtesy, not a contract: a collector that
	// returns nothing (or something else entirely) is still a
	// successful send.
	var r struct {
		Latest string `json:"latest"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err == nil {
		_ = json.Unmarshal(data, &r)
	}
	return true, r.Latest
}

// anonymizeProject hashes the project name so we can see cardinality
// without knowing actual project names.
func anonymizeProject(name string) string {
	h := sha256.Sum256([]byte(name))
	return fmt.Sprintf("proj_%s", hex.EncodeToString(h[:6]))
}
