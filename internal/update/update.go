// Package update implements a polite once-per-day version-check nag.
//
// On every shmem command invocation, MaybeNotify is called with the
// running binary's version. It compares against the latest released
// version cached in ~/.shmem/.update-check.json and prints a small
// notice to stderr when the binary is behind. If the cache is stale
// (older than 20h) it spawns a background goroutine to refresh the
// cache; the refresh result is surfaced on the next invocation, not
// this one. Network I/O therefore never blocks command latency.
//
// Source of truth: the latest release of the public homebrew-tap repo
// (second-moment-ai/homebrew-tap), where goreleaser publishes every
// release. Two sources are asked at once and the newer answer wins:
// shmem's own host (GET /v1/latest on shmem.secondmoment.ai, which looks
// the release up on GitHub and caches it; see internal/ping), and GitHub
// itself — the releases/latest redirect on github.com, which draws on
// no API quota, then the unauthenticated Releases API if that fails.
// See latestURL and releasesLatestURL.
//
// This check is on by default, and deliberately so: it sends no
// identifier of any kind, and a user running a binary with a known bug
// is better off hearing about it. That is why it does not share a
// switch with the usage heartbeat, which is opt-in — see the package
// comment on internal/telemetry.
//
// What the check does disclose is what any HTTP request does: the
// address it comes from, and a User-Agent naming the shmem version, OS
// and architecture (e.g. "shmem/v0.3.47 (darwin/arm64)"). shmem's
// hosted service logs those requests and counts them, keyed by a
// one-way hash of address and User-Agent, as a rough count of active
// installs; the raw address is not forwarded anywhere. Point
// SHMEM_UPDATE_CHECK_URL elsewhere, or opt out below, to avoid that.
//
// Honored opt-outs (any one suppresses the check entirely):
//   - SHMEM_TELEMETRY=off, or ~/.shmem/telemetry == "off"
//     (master kill switch: the user said no network calls, and this is
//     a network call)
//   - SHMEM_NO_UPDATE_CHECK=1 (finer-grained: leaves the rest alone)
//   - current version is "dev" or empty (unreleased build)
//   - running under CI
//
// Display is gated separately from the check, and skipped entirely for
// init/install/hook/docs/version/help/upgrade. On a TTY, a behind binary gets
// the full multi-line notice on every non-excluded command. When stderr
// is a pipe — which is every agent-mediated invocation (Claude Code
// Bash calls, wrappers, CI) — a compact single-line nudge is printed
// instead, at most once per 24h per machine, so an agent driving shmem
// learns an upgrade exists without scripts drowning in repeats.
//
// The background cache refresh is gated only by the opt-outs above,
// never by the display rules. This matters: on machines where shmem
// runs solely under an agent (hooks and piped CLI calls), the old
// TTY-gated design never even fetched the latest version, so those
// machines sat releases behind with no state file at all.
//
// The first-party answer can also carry operator notices
// (internal/notice), which are cached with the version and shown on the
// same surfaces: stderr, with a per-notice once-a-day limit shared with
// the MCP read results (TakeNotices), and in full by status and get_stats
// (ActiveNotices). The opt-outs above silence them too.
//
// No identifier is sent. The fetch is anonymous (no auth, no
// anonymousId, no machine fingerprint).
package update

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/second-moment-ai/shmem/internal/notice"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// latestURL is shmem's own endpoint for the latest release, answered
// from a server-side cache (internal/ping). It lets the hosted service
// count update checks as a rough measure of active installs.
// SHMEM_UPDATE_CHECK_URL overrides it (an organization's own shmem
// server answers the same path). GitHub is asked at the same time, so a
// slow, stale or unreachable first-party host costs nothing.
//
// releasesLatestURL is the tap's releases/latest page on github.com,
// which redirects to .../releases/tag/vX.Y.Z. It is the preferred source,
// as in scripts/install.sh: the REST API's unauthenticated quota is 60
// requests per hour per IP, shared by everyone behind the address, so an
// office or CI pool can exhaust it between them and `shmem upgrade` then
// fails for a reason none of them caused. The redirect draws on no quota.
//
// releasesAPIURL is the fallback, in case the redirect's shape changes.
// Both are vars so tests can point them at local servers or an
// unroutable address and stay hermetic.
var (
	latestURL         = "https://shmem.secondmoment.ai/v1/latest"
	releasesLatestURL = "https://github.com/second-moment-ai/homebrew-tap/releases/latest"
	releasesAPIURL    = "https://api.github.com/repos/second-moment-ai/homebrew-tap/releases/latest"
)

const (
	// tapReleasesURL is the public download surface for users who want
	// to grab a tarball manually.
	tapReleasesURL = "https://github.com/second-moment-ai/homebrew-tap/releases"

	stateFileName = ".update-check.json"
	// minCheckGap matches telemetry.Heartbeat's 20h cadence — one
	// network call per ~day per machine, regardless of how many
	// shmem invocations happen in between.
	minCheckGap = 20 * time.Hour
	// minNudgeGap rate-limits the single-line non-TTY nudge. Agent
	// sessions can invoke shmem dozens of times an hour; one line per
	// day is enough for the agent to notice and relay.
	minNudgeGap = 24 * time.Hour
	// noticeGap is how often a warning or critical notice repeats; an
	// info notice shows once.
	noticeGap = 24 * time.Hour
	// noticeTTL is how long a cached notice list stands without the
	// host confirming it.
	noticeTTL   = 7 * 24 * time.Hour
	httpTimeout = 3 * time.Second
)

type cachedState struct {
	LastCheck     time.Time `json:"last_check"`
	LatestVersion string    `json:"latest_version"`
	// LastNudge is when the non-TTY (agent-facing) nudge last printed.
	// The TTY notice is deliberately not rate-limited — a human at a
	// terminal sees it only when they run a command anyway.
	LastNudge time.Time `json:"last_nudge,omitempty"`
	// Notices are the operator notices shmem's own host (or
	// SHMEM_UPDATE_CHECK_URL's) sent with its last answer, already
	// cleaned; see internal/notice. NoticesFetched is when that was:
	// a list that has not been confirmed in noticeTTL is ignored, so a
	// host that stops answering cannot leave a notice up forever.
	Notices        []notice.Notice `json:"notices,omitempty"`
	NoticesFetched time.Time       `json:"notices_fetched,omitempty"`
	// NoticesShown is when each notice, by ID, was last shown on a
	// surface that rate-limits them (stderr, MCP read results).
	NoticesShown map[string]time.Time `json:"notices_shown,omitempty"`
}

// MaybeNotify is the only public entry point. It prints a notice when
// the running binary is behind the cached latest release and
// (independently) kicks off a background refresh when the cache is
// stale. Both branches are best-effort: any error along either path is
// silently swallowed.
//
// currentVersion is the build-tagged version (e.g. "v0.2.10"; may carry
// a trailing " (commit)" — stripped during comparison).
//
// calledCmd is the resolved cobra command name (root.CalledAs returns
// "" for the root command itself, which we treat as a no-op surface).
//
// stderr is the writer the notice prints to; pass os.Stderr in
// production. Tests pass a *os.File backed by a pipe so we can capture.
func MaybeNotify(currentVersion string, stderr io.Writer, calledCmd string) {
	if !shouldCheck(currentVersion) {
		return
	}
	state, _ := readState()
	behind := state.LatestVersion != "" && compareVersions(currentVersion, state.LatestVersion) < 0
	if behind && displayAllowed(calledCmd) {
		if isTTY(stderr) {
			printNotice(stderr, currentVersion, state.LatestVersion)
		} else if time.Since(state.LastNudge) >= minNudgeGap {
			// Non-TTY: agent-mediated invocation, pipe, or CI. One
			// compact line, at most once per day. Best-effort state
			// write; losing it to a race just means one extra line.
			printAgentNudge(stderr, currentVersion, state.LatestVersion)
			state.LastNudge = time.Now().UTC()
			_ = writeState(state)
		}
	}
	if displayAllowed(calledCmd) {
		if due := takeDue(&state, currentVersion, time.Now().UTC()); len(due) > 0 {
			for _, n := range due {
				fmt.Fprintln(stderr, n.Format())
			}
			_ = writeState(state)
		}
	}
	if time.Since(state.LastCheck) >= minCheckGap {
		// Background refresh; the result lands in the state file
		// for the next invocation. We deliberately don't wait for
		// it — adding 0-3s of latency to every shmem command for a
		// nice-to-have nag is the wrong trade.
		refreshers.Add(1)
		go func() {
			defer refreshers.Done()
			refreshLatest()
		}()
	}
}

// refreshers tracks in-flight background refresh goroutines. Production
// code never waits on it (process exit abandons a refresh by design);
// tests drain it at test boundaries because a leaked refresh resolves
// $HOME when it runs and would write stale state into a later test's
// scratch home.
var refreshers sync.WaitGroup

// Allowed reports whether shmem may learn about new releases at all —
// by fetching, or by any other route. Every path that writes the
// cached latest version must consult it, not just the fetcher: the
// user's complaint is "stop telling me about upgrades", and a notice
// is equally unwanted whether the version behind it arrived from the
// releases API or rode along on something else.
//
// That is not hypothetical. The heartbeat response carries the latest
// version as a convenience, and recording it without this check let an
// opted-in user who had set SHMEM_NO_UPDATE_CHECK=1 — the pairing the
// docs explicitly endorse — get update notices anyway.
//
// Note the telemetry gate is VersionChecksAllowed, not Enabled: usage
// reporting is opt-in and off for most people, and that must not take
// the version check down with it.
func Allowed() bool {
	if os.Getenv("SHMEM_NO_UPDATE_CHECK") != "" {
		return false
	}
	// Master kill switch — an explicit telemetry "off" also suppresses
	// the version check. They said "no phone home"; the GitHub release
	// fetch is also a phone home.
	return telemetry.VersionChecksAllowed()
}

// shouldCheck gates the version check itself — the explicit opt-outs
// and unreleased builds, nothing else. Display is gated separately so
// that machines used only through agents and hooks still refresh the
// cache.
func shouldCheck(currentVersion string) bool {
	if !Allowed() {
		return false
	}
	if currentVersion == "" || currentVersion == "dev" {
		return false
	}
	return true
}

// displayAllowed reports whether a notice may print for this command.
// Self-referential or noise-prone commands stay silent:
//
// init/install: the user is mid-setup; nagging them to upgrade a
// binary they just installed is rude.
// hook: runs as a subprocess of every Claude Code turn; must stay
// silent to avoid spamming the agent. (The background refresh still
// runs on hook invocations — display and check are independent.)
// docs/version/help: informational; the user isn't doing work.
// upgrade: the just-upgraded process is still the pre-upgrade build, so
// a notice here reports a stale current version and nags the user to
// install the release they just installed.
func displayAllowed(calledCmd string) bool {
	switch calledCmd {
	case "init", "install", "hook", "docs", "version", "help", "upgrade", "":
		return false
	}
	return true
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && isatty.IsTerminal(f.Fd())
}

func readState() (cachedState, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return cachedState{}, err
	}
	data, err := os.ReadFile(filepath.Join(home, ".shmem", stateFileName))
	if err != nil {
		return cachedState{}, err
	}
	var s cachedState
	if err := json.Unmarshal(data, &s); err != nil {
		return cachedState{}, err
	}
	return s, nil
}

// writeState persists the state atomically: temp file + rename. A plain
// WriteFile here gets torn in practice — the refresh goroutine is never
// waited on, and a capture-hook process exiting mid-write leaves a
// 0-byte state file (observed in the wild) that reads as zero state
// forever after, so the cache never heals and every invocation
// re-spawns the refresh.
func writeState(s cachedState) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".shmem")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, stateFileName+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, stateFileName))
}

// RecordCheck stamps a successfully-determined latest version into the
// cached state, exactly as the background refresh would. Callers that
// fetch the latest release themselves (e.g. `admin status`'s live probe)
// use it so one probe heals an empty or torn cache for every other
// surface — the nudge, the MCP get_stats notice.
//
// It is a no-op when the user has opted out of update checks: this
// cache is what every notice reads, so writing it would route around
// the opt-out no matter where the version came from.
func RecordCheck(latest string) {
	if !Allowed() {
		return
	}
	state, _ := readState()
	state.LastCheck = time.Now().UTC()
	state.LatestVersion = latest
	_ = writeState(state)
}

func refreshLatest() {
	// Stamp the attempt before fetching, not after. This goroutine is
	// never waited on, and short-lived processes (the capture hook
	// especially, which fires every agent turn) can exit mid-fetch; if
	// the stamp only landed on completion, every one of those
	// invocations would start a fresh network call — a request per
	// agent turn against GitHub's 60/hour anonymous limit. Stamping up
	// front bounds it to one attempt per minCheckGap no matter what;
	// LatestVersion just waits for the first invocation that lives the
	// ~half second the fetch takes.
	state, _ := readState()
	state.LastCheck = time.Now().UTC()
	_ = writeState(state)

	// Record each answer as it lands rather than waiting for both: a
	// short-lived process may not live to see the slower source, and
	// one valid answer is enough. A later, newer answer overwrites it.
	var mu sync.Mutex
	_ = fetchLatestEach(func(tag string) {
		mu.Lock()
		defer mu.Unlock()
		state, _ := readState()
		if state.LatestVersion == "" || compareVersions(tag, state.LatestVersion) > 0 {
			state.LatestVersion = tag
			_ = writeState(state)
		}
	}, func(ns []notice.Notice) {
		mu.Lock()
		defer mu.Unlock()
		state, _ := readState()
		recordNotices(&state, ns, time.Now().UTC())
		_ = writeState(state)
	})
}

// recordNotices replaces the cached notice list with ns, the host's
// whole current list (an empty one withdraws every notice), and forgets
// when withdrawn notices were shown.
func recordNotices(state *cachedState, ns []notice.Notice, now time.Time) {
	state.Notices = ns
	state.NoticesFetched = now
	for id := range state.NoticesShown {
		if !slices.ContainsFunc(ns, func(n notice.Notice) bool { return n.ID == id }) {
			delete(state.NoticesShown, id)
		}
	}
}

// activeNotices returns the cached notices that apply to version at now.
func activeNotices(state cachedState, version string, now time.Time) []notice.Notice {
	if now.Sub(state.NoticesFetched) > noticeTTL {
		return nil
	}
	var out []notice.Notice
	for _, n := range state.Notices {
		if n.Applies(version, now) {
			out = append(out, n)
		}
	}
	return out
}

// takeDue returns the active notices due to be shown at now, and marks
// them shown in state; the caller writes it. An info notice is due once,
// a warning or critical one every noticeGap.
func takeDue(state *cachedState, version string, now time.Time) []notice.Notice {
	var due []notice.Notice
	for _, n := range activeNotices(*state, version, now) {
		last, shown := state.NoticesShown[n.ID]
		if shown && (n.Severity == notice.Info || now.Sub(last) < noticeGap) {
			continue
		}
		if state.NoticesShown == nil {
			state.NoticesShown = map[string]time.Time{}
		}
		state.NoticesShown[n.ID] = now
		due = append(due, n)
	}
	return due
}

// ActiveNotices returns the operator notices that apply to
// currentVersion, from the cached state alone — never the network — for
// surfaces that list them on request (`shmem status`, get_stats). Nil
// when the user has opted out of update checks.
func ActiveNotices(currentVersion string) []notice.Notice {
	if !Allowed() {
		return nil
	}
	state, _ := readState()
	return activeNotices(state, currentVersion, time.Now().UTC())
}

// TakeNotices returns the operator notices due to be shown to
// currentVersion's user now, and records them as shown, sharing the
// rate limit stderr uses: for surfaces an agent reads unasked (MCP read
// results). Nil when nothing is due or the user has opted out.
func TakeNotices(currentVersion string) []notice.Notice {
	if !Allowed() {
		return nil
	}
	state, err := readState()
	if err != nil {
		return nil
	}
	due := takeDue(&state, currentVersion, time.Now().UTC())
	if len(due) > 0 {
		_ = writeState(state)
	}
	return due
}

// fetchLatest returns the latest released tag (e.g. "v0.2.25"), the
// newer of the answers from shmem's own host and from GitHub. It waits
// for both (each bounded by httpTimeout), so an explicit lookup never
// settles for the server's up-to-an-hour-old cache when GitHub already
// has a newer tag. The error names every failure.
func fetchLatest() (string, error) {
	var mu sync.Mutex
	best := ""
	err := fetchLatestEach(func(tag string) {
		mu.Lock()
		defer mu.Unlock()
		if best == "" || compareVersions(tag, best) > 0 {
			best = tag
		}
	}, nil)
	if best == "" {
		return "", err
	}
	return best, nil
}

// fetchLatestEach asks shmem's own host and GitHub concurrently, calls
// found with each valid answer as it arrives, and returns once both are
// done: nil if any answered, else an error naming every failure. Asking
// both at once means a first-party host that hangs, rather than
// refusing, cannot starve the GitHub fallback.
//
// notices, when not nil, gets the first-party host's notice list
// whenever that host answers, even with none; GitHub carries none.
func fetchLatestEach(found func(string), notices func([]notice.Notice)) error {
	firstParty := func() (string, error) {
		tag, ns, err := fetchFirstParty()
		if err == nil && notices != nil {
			notices(ns)
		}
		return tag, err
	}
	sources := []func() (string, error){firstParty, FetchLatestFromGitHub}
	errs := make([]error, len(sources))
	var wg sync.WaitGroup
	for i, src := range sources {
		wg.Add(1)
		go func(i int, src func() (string, error)) {
			defer wg.Done()
			tag, err := src()
			if err != nil {
				errs[i] = err
				return
			}
			found(tag)
		}(i, src)
	}
	wg.Wait()
	if errs[0] != nil && errs[1] != nil {
		return fmt.Errorf("%v; %v", errs[0], errs[1])
	}
	return nil
}

// releaseTag is the shape a release version must have to be believed
// from shmem's own host (or whatever SHMEM_UPDATE_CHECK_URL names):
// vMAJOR.MINOR.PATCH, with an optional pre-release suffix.
var releaseTag = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// FetchLatestFromGitHub returns the latest released tag from GitHub
// alone: the releases/latest redirect, or the REST API when that fails.
// The error names both failures. It is what the server behind latestURL
// uses, since asking itself would be circular.
func FetchLatestFromGitHub() (string, error) {
	tag, rerr := fetchLatestFromRedirect()
	if rerr == nil {
		return tag, nil
	}
	tag, aerr := fetchLatestFromAPI()
	if aerr == nil {
		return tag, nil
	}
	return "", fmt.Errorf("%v; %v", rerr, aerr)
}

// checkURL is latestURL unless SHMEM_UPDATE_CHECK_URL overrides it.
func checkURL() string {
	if u := strings.TrimSpace(os.Getenv("SHMEM_UPDATE_CHECK_URL")); u != "" {
		return u
	}
	return latestURL
}

// userAgent names the running shmem's version and platform, e.g.
// "shmem/v0.3.47 (darwin/arm64)". It carries nothing about the machine
// or its user beyond that.
func userAgent() string {
	v := trimVersion(telemetry.Version)
	if v == "" {
		v = "unknown"
	}
	return fmt.Sprintf("shmem/%s (%s/%s)", v, runtime.GOOS, runtime.GOARCH)
}

// fetchLatestFromFirstParty reads {"latest":"vX.Y.Z"} from checkURL.
func fetchLatestFromFirstParty() (string, error) {
	tag, _, err := fetchFirstParty()
	return tag, err
}

// fetchFirstParty reads {"latest":"vX.Y.Z","notices":[...]} from
// checkURL. The notices come back cleaned (notice.Clean), with links
// kept only on checkURL's own host; a malformed notice list costs the
// notices, never the version.
func fetchFirstParty() (string, []notice.Notice, error) {
	tag, ns, err := fetchFirstPartyRaw()
	if err != nil {
		return "", nil, err
	}
	host := ""
	if u, perr := url.Parse(checkURL()); perr == nil {
		host = u.Hostname()
	}
	if host == "" {
		host = "invalid." // never matches: drop every link
	}
	return tag, notice.Clean(ns, host, time.Now().UTC()), nil
}

func fetchFirstPartyRaw() (string, []notice.Notice, error) {
	client := &http.Client{Timeout: httpTimeout}
	req, err := http.NewRequest("GET", checkURL(), nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("fetch latest from shmem: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", nil, fmt.Errorf("fetch latest from shmem: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", nil, fmt.Errorf("read latest from shmem: %w", err)
	}
	var r struct {
		Latest string `json:"latest"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", nil, fmt.Errorf("parse latest from shmem: %w", err)
	}
	tag := strings.TrimSpace(r.Latest)
	if !releaseTag.MatchString(tag) {
		return "", nil, fmt.Errorf("latest from shmem: unusable version %q", r.Latest)
	}
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	// Decoded on its own, so a notice list this client can't read
	// (a field of the wrong type, say) never costs it the version.
	var n struct {
		Notices []notice.Notice `json:"notices"`
	}
	_ = json.Unmarshal(body, &n)
	return tag, n.Notices, nil
}

// fetchLatestFromRedirect asks github.com for the tap's releases/latest
// page without following the redirect, and reads the tag from where it
// points (.../releases/tag/vX.Y.Z).
func fetchLatestFromRedirect() (string, error) {
	client := &http.Client{
		Timeout: httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest("HEAD", releasesLatestURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch releases/latest: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return "", fmt.Errorf("fetch releases/latest: HTTP %d, expected a redirect", resp.StatusCode)
	}
	return parseLatestRedirect(resp.Header.Get("Location"))
}

// parseLatestRedirect extracts the tag from a releases/latest redirect
// target such as https://github.com/o/r/releases/tag/v0.2.25. Returns a
// v-prefixed tag.
func parseLatestRedirect(location string) (string, error) {
	const marker = "/releases/tag/"
	i := strings.LastIndex(location, marker)
	if i < 0 {
		return "", fmt.Errorf("releases/latest redirected to %q, not a release tag", location)
	}
	tag := location[i+len(marker):]
	if j := strings.IndexAny(tag, "?#/"); j >= 0 {
		tag = tag[:j]
	}
	if tag == "" || strings.ContainsAny(tag, " \t") {
		return "", fmt.Errorf("releases/latest redirected to %q, not a release tag", location)
	}
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	return tag, nil
}

// fetchLatestFromAPI calls the GitHub Releases API and returns the
// latest tag_name (e.g. "v0.2.25"). The tap repo is public so no auth
// is required. It is the fallback; see releasesLatestURL.
func fetchLatestFromAPI() (string, error) {
	client := &http.Client{Timeout: httpTimeout}
	req, err := http.NewRequest("GET", releasesAPIURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch releases API: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("fetch releases API: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", fmt.Errorf("read releases API: %w", err)
	}
	return parseReleaseTag(body)
}

// parseReleaseTag extracts the "tag_name" field from a GitHub Releases
// API JSON response. Returns a v-prefixed tag (e.g. "v0.2.25").
func parseReleaseTag(body []byte) (string, error) {
	var r struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", fmt.Errorf("parse releases JSON: %w", err)
	}
	if r.TagName == "" {
		return "", fmt.Errorf("releases API returned empty tag_name")
	}
	tag := r.TagName
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	return tag, nil
}

// printAgentNudge is the non-TTY form of the notice: a single line an
// agent reading piped stderr can notice and relay to its user, compact
// enough not to pollute scripts and CI logs (and rate-limited to once
// per minNudgeGap by the caller).
func printAgentNudge(w io.Writer, current, latest string) {
	fmt.Fprintf(w, "shmem %s installed, %s available — run 'shmem upgrade' (daily notice; silence: SHMEM_NO_UPDATE_CHECK=1)\n",
		trimVersion(current), latest)
}

func printNotice(w io.Writer, current, latest string) {
	fmt.Fprintf(w, "\nshmem %s → %s available\n", trimVersion(current), latest)
	fmt.Fprintln(w, "Upgrade: shmem upgrade")
	fmt.Fprintf(w, "  or:    %s/tag/%s\n", tapReleasesURL, latest)
	fmt.Fprintln(w, "(silence: SHMEM_NO_UPDATE_CHECK=1)")
}

// InstalledViaBrew returns true if the running executable lives under a
// Homebrew prefix on macOS (Apple Silicon or Intel) or Linuxbrew.
func InstalledViaBrew() bool {
	return installedViaBrew()
}

// CompareVersions is the public form of the version-comparator used
// by MaybeNotify. Returns -1/0/+1 if a is older/equal/newer than b.
// Pre-release suffixes are ignored (compares on major.minor.patch only).
func CompareVersions(a, b string) int {
	return compareVersions(a, b)
}

// CachedStatus reports the latest release recorded by the background
// update check and whether currentVersion is behind it. It reads only
// the on-disk state file — never the network — so it is safe on hot
// paths (MCP tool handlers, status lines). latest is "" when no check
// has completed on this machine yet.
func CachedStatus(currentVersion string) (latest string, behind bool) {
	state, _ := readState()
	if state.LatestVersion == "" {
		return "", false
	}
	return state.LatestVersion, compareVersions(currentVersion, state.LatestVersion) < 0
}

// FetchLatestVersion looks up the latest released version (see
// fetchLatest) and returns it as a "vX.Y.Z" string. Bypasses the
// once-per-day cache used by MaybeNotify — callers (e.g. `shmem
// upgrade`) want the current truth.
func FetchLatestVersion() (string, error) {
	return fetchLatest()
}

// installedViaBrew returns true if the running executable lives under a
// Homebrew prefix on macOS (Apple Silicon or Intel) or Linuxbrew.
// Symlinks are resolved because `brew install` puts the real binary in
// Cellar/ and symlinks it into bin/.
func installedViaBrew() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		resolved = exe
	}
	prefixes := []string{
		"/opt/homebrew/",              // Apple Silicon
		"/usr/local/Cellar/",          // Intel macOS
		"/usr/local/Homebrew/",        // Intel macOS (older layout)
		"/home/linuxbrew/.linuxbrew/", // Linuxbrew
	}
	for _, p := range prefixes {
		if strings.HasPrefix(resolved, p) {
			return true
		}
	}
	return false
}

// trimVersion strips a trailing " (commit)" suffix that Execute appends
// when a commit hash is present, so the notice reads "v0.2.6 → v0.2.10"
// not "v0.2.6 (abc1234) → v0.2.10".
func trimVersion(v string) string {
	if i := strings.Index(v, " "); i >= 0 {
		return v[:i]
	}
	return v
}

// compareVersions returns -1/0/+1 if a is older/equal/newer than b.
// Leading "v" and trailing " (...)" are stripped. Pre-release suffixes
// (-rc1, -beta) are ignored — we compare on major.minor.patch only.
// This is sufficient for the nag's purpose; we are not implementing
// full semver.
func compareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

func versionParts(s string) [3]int {
	s = trimVersion(s)
	s = strings.TrimPrefix(s, "v")
	// Strip pre-release / build suffixes at the first non-digit-dot.
	cleaned := strings.Builder{}
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == '.' {
			cleaned.WriteRune(r)
		} else {
			break
		}
	}
	var out [3]int
	for i, p := range strings.SplitN(cleaned.String(), ".", 3) {
		if i >= 3 {
			break
		}
		n := 0
		for _, r := range p {
			if r >= '0' && r <= '9' {
				n = n*10 + int(r-'0')
			}
		}
		out[i] = n
	}
	return out
}
