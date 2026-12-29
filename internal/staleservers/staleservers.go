// Package staleservers restarts agent MCP servers an upgrade left behind.
//
// A stdio shmem-mcp swaps itself for a newly installed binary at its next
// request once nothing is in flight (mcpserver/stdio_replace.go). Through
// v0.3.58 it counted the subscriptions/listen stream that clients on the
// 2026-07-28 MCP protocol hold open for the whole session as in flight,
// so under Claude Code the swap never happened: every session kept its
// old server, and once the new CLI migrated the store, that server
// refused it on every call until the session was restarted.
//
// Those servers run the old code, so no fix inside shmem-mcp reaches
// them. The first run of a new CLI after an upgrade from such a release
// does instead: it stops the user's stdio shmem-mcp processes that
// started before the installed binary and were launched by Claude Code,
// which starts a fresh server, on the new binary, at the session's next
// shmem call. Other clients are left alone: they may not restart a
// server that exits, and on the older protocol their servers swap.
package staleservers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/update"
)

const (
	// OptOutEnv, set to anything, turns the restart off.
	OptOutEnv = "SHMEM_NO_STALE_RESTART"
	// FixedIn is the first release whose stdio servers swap themselves
	// under a client holding a listen stream open. After an upgrade from
	// it or later, nothing needs restarting.
	FixedIn = "0.3.59"

	stateFileName = ".stale-servers.json"
)

// State records the last CLI version that ran the check, and what it did.
type State struct {
	Version   string    `json:"version"`
	At        time.Time `json:"at"`
	Restarted int       `json:"restarted,omitempty"`
}

// MaybeRestart runs the check once per installed version. It is quick
// when there is nothing to do (one small file read) and never fails the
// command that calls it.
func MaybeRestart(version string) {
	if version == "" || version == "dev" || os.Getenv(OptOutEnv) != "" || !canSignal {
		return
	}
	path, err := statePath()
	if err != nil {
		return
	}
	prev := lastState(path)
	if prev.Version == version {
		return
	}
	exe, installed, ok := installedServerFunc()
	if !ok || installed.Before(selfInstalledFunc()) {
		// Mid-upgrade: this shmem is in place, the shmem-mcp beside it
		// isn't yet. Scanning now would compare servers with the old
		// one, so leave the version unclaimed for a run after it lands.
		return
	}
	st := State{Version: version, At: time.Now()}
	// Claim the version before scanning, so the burst of hooks a session
	// fires at once scans once; a lost race only signals a process twice.
	if writeState(path, st) != nil {
		return
	}
	if !needsRestart(prev.Version) {
		return
	}
	out, err := listProcesses()
	if err != nil {
		return
	}
	pids := Stale(ParsePS(out), Criteria{
		UID:         os.Getuid(),
		Exe:         exe,
		InstalledAt: installed,
		Now:         time.Now(),
		Resolve:     resolveExe,
	})
	for _, pid := range pids {
		if terminate(pid) == nil {
			st.Restarted++
		}
	}
	if st.Restarted > 0 {
		writeState(path, st)
	}
}

// NoteInstalled records an install of version by a newer CLI (`shmem
// upgrade --version`). A build from before FixedIn never writes the state
// file, so without this a later upgrade would take the newer version that
// ran last for the one whose servers are running, and skip them.
func NoteInstalled(version string) {
	if update.CompareVersions(version, FixedIn) >= 0 {
		return
	}
	if path, err := statePath(); err == nil {
		writeState(path, State{Version: strings.TrimPrefix(version, "v"), At: time.Now()})
	}
}

// LastRun reports the most recent check, for `shmem admin status`.
func LastRun() (State, bool) {
	path, err := statePath()
	if err != nil {
		return State{}, false
	}
	st := lastState(path)
	return st, st.Version != ""
}

// lastState is the record a run goes by: the one in its root at path,
// or the one in ~/.shmem when the root is elsewhere and that one is more
// recent.
//
// A run writes only to its root, but the servers a restart stops are the
// machine's, so the record of the default root bears on them too. A root
// that has never run the check is not an upgrade from before the fix
// when ~/.shmem shows a fixed release has run: scanning there would stop
// healthy servers, which keep their start time when they swap binaries.
// And a downgrade is noted by `shmem upgrade` under the terminal's root,
// while hooks installed for another root read theirs.
func lastState(path string) State {
	st, _ := readState(path)
	home, err := os.UserHomeDir()
	if err != nil {
		return st
	}
	homePath := filepath.Join(home, ".shmem", stateFileName)
	if filepath.Clean(homePath) == filepath.Clean(path) {
		return st
	}
	if other, err := readState(homePath); err == nil && other.At.After(st.At) {
		return other
	}
	return st
}

// listProcesses returns the process table the scan reads. A variable so
// tests can count scans without running one.
var listProcesses = func() ([]byte, error) {
	return exec.Command("ps", "-axo", "pid=,ppid=,uid=,etime=,args=").Output()
}

// needsRestart reports whether servers the previous CLI version left
// running can be stuck. No record means the previous version predates
// this check, and so the fix.
func needsRestart(prev string) bool {
	return prev == "" || update.CompareVersions(prev, FixedIn) < 0
}

// installedServer returns the shmem-mcp installed beside this binary and
// when it was put there.
func installedServer() (string, time.Time, bool) {
	self, err := os.Executable()
	if err != nil {
		return "", time.Time{}, false
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	exe := filepath.Join(filepath.Dir(self), "shmem-mcp")
	info, err := os.Stat(exe)
	if err != nil || !info.Mode().IsRegular() {
		return "", time.Time{}, false
	}
	return exe, installedAt(info), true
}

// Lookups of the installed binaries; tests stub them.
var (
	installedServerFunc = installedServer
	selfInstalledFunc   = selfInstalled
)

// selfInstalled is when the running shmem binary was installed; zero if
// unknown, which doesn't hold the check off.
func selfInstalled() time.Time {
	self, err := os.Executable()
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(self)
	if err != nil {
		return time.Time{}
	}
	return installedAt(info)
}

// resolveExe turns a process's argv[0] into the path it names: as given
// when it has a slash, else looked up on PATH.
func resolveExe(argv0 string) string {
	p := argv0
	if !strings.Contains(p, "/") {
		found, err := exec.LookPath(p)
		if err != nil {
			return ""
		}
		p = found
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return p
}

// Proc is one row of ps output.
type Proc struct {
	PID, PPID, UID int
	Elapsed        time.Duration
	Args           []string
}

// ParsePS reads `ps -axo pid=,ppid=,uid=,etime=,args=` output.
func ParsePS(out []byte) []Proc {
	var procs []Proc
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		uid, err3 := strconv.Atoi(f[2])
		elapsed, ok := parseEtime(f[3])
		if err1 != nil || err2 != nil || err3 != nil || !ok {
			continue
		}
		procs = append(procs, Proc{PID: pid, PPID: ppid, UID: uid, Elapsed: elapsed, Args: f[4:]})
	}
	return procs
}

// parseEtime reads ps's elapsed time, [[dd-]hh:]mm:ss.
func parseEtime(s string) (time.Duration, bool) {
	var days int
	if i := strings.IndexByte(s, '-'); i >= 0 {
		d, err := strconv.Atoi(s[:i])
		if err != nil {
			return 0, false
		}
		days, s = d, s[i+1:]
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, false
		}
		total = total*60 + n
	}
	return time.Duration(days)*24*time.Hour + time.Duration(total)*time.Second, true
}

// Criteria select the servers to restart.
type Criteria struct {
	UID         int
	Exe         string    // the installed shmem-mcp
	InstalledAt time.Time // when it was installed
	Now         time.Time
	// Resolve maps a process's argv[0] to the file it names.
	Resolve func(argv0 string) string
}

// startSlack absorbs ps's one-second resolution: a server started in the
// same second as the install may already run the new binary.
const startSlack = 2 * time.Second

// Stale returns the pids of the user's stdio shmem-mcp servers that run
// the installed path, started before the binary there was installed, and
// were launched by Claude Code.
func Stale(procs []Proc, c Criteria) []int {
	byPID := make(map[int]Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	var pids []int
	for _, p := range procs {
		if p.UID != c.UID || len(p.Args) == 0 || filepath.Base(p.Args[0]) != "shmem-mcp" {
			continue
		}
		if !stdioServer(p.Args[1:]) || c.Resolve(p.Args[0]) != c.Exe {
			continue
		}
		if !c.Now.Add(-p.Elapsed).Before(c.InstalledAt.Add(-startSlack)) {
			continue
		}
		if parent, ok := byPID[p.PPID]; !ok || !claudeCode(parent.Args) {
			continue
		}
		pids = append(pids, p.PID)
	}
	return pids
}

// stdioServer reports whether shmem-mcp's arguments leave it on stdio: an
// HTTP server is a service its manager restarts, not an agent's child.
func stdioServer(args []string) bool {
	for i, a := range args {
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") {
			continue
		}
		switch name {
		case "transport":
			if !hasValue && i+1 < len(args) {
				value = args[i+1]
			}
			if value != "stdio" {
				return false
			}
		case "port", "host":
			return false
		}
	}
	return true
}

// claudeCode reports whether a process is Claude Code: the native build
// (installed under .../claude/versions/<version>, or on PATH as claude)
// or the npm package.
func claudeCode(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if filepath.Base(args[0]) == "claude" || strings.Contains(args[0], "/claude/versions/") {
		return true
	}
	for _, a := range args {
		if strings.Contains(a, "@anthropic-ai/claude-code") {
			return true
		}
	}
	return false
}

// statePath is the state file a run writes: the one in the shmem root,
// SHMEM_ROOT or else ~/.shmem. It follows the root so that a CLI pointed
// at another one, as a sandbox running a newer build is, records its
// runs there. Written to ~/.shmem, that newer version would read as the
// one the installed release last ran, and the upgrade that needs the
// restart would skip it. lastState is what a run reads.
func statePath() (string, error) {
	if root := os.Getenv("SHMEM_ROOT"); root != "" {
		return filepath.Join(root, stateFileName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".shmem", stateFileName), nil
}

func readState(path string) (State, error) {
	var st State
	data, err := os.ReadFile(path)
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(data, &st)
	return st, err
}

// writeState replaces the state file atomically.
func writeState(path string, st State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), stateFileName+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
