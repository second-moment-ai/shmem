package staleservers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestParseEtime(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"00:05":       5 * time.Second,
		"12:34":       12*time.Minute + 34*time.Second,
		"01:02:03":    time.Hour + 2*time.Minute + 3*time.Second,
		"15-18:05:22": 15*24*time.Hour + 18*time.Hour + 5*time.Minute + 22*time.Second,
	} {
		got, ok := parseEtime(in)
		if !ok || got != want {
			t.Errorf("parseEtime(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "5", "a:b", "1-2", "1:2:3:4"} {
		if _, ok := parseEtime(bad); ok {
			t.Errorf("parseEtime(%q) accepted", bad)
		}
	}
}

// A process table shaped like a machine running Claude Code under Remote
// Control, a day after shmem was upgraded at 07:19.
const psOut = `    1     0     0 16-02:00:00 /sbin/launchd
 2137  1319   501 15-14:05:00 claude remote-control
31309  2137   501 18:15:00 /Users/u/.local/share/claude/versions/2.1.339 --print --sdk-url https://api.anthropic.com/v1/code/sessions/x
31337 31309   501 18:15:00 shmem-mcp
40000  2137   501 01:00 /Users/u/.local/share/claude/versions/2.1.339 --print --sdk-url https://api.anthropic.com/v1/code/sessions/y
40001 40000   501 01:00 shmem-mcp
50000     1   501 2-00:00:00 /usr/local/bin/codex
50001 50000   501 2-00:00:00 shmem-mcp
60000     1   501 2-00:00:00 /usr/bin/systemd --user
60001 60000   501 2-00:00:00 shmem-mcp --transport streamable-http --port 8705
70000  2137   501 18:15:00 /Users/u/.local/share/claude/versions/2.1.339 --print
70001 70000   502 18:15:00 shmem-mcp
80000  2137   501 18:15:00 /Users/u/.local/share/claude/versions/2.1.339 --print
80001 80000   501 18:15:00 /opt/other/shmem-mcp
90000     1   501 18:15:00 node /usr/lib/node_modules/@anthropic-ai/claude-code/cli.js
90001 90000   501 18:15:00 /Users/u/.local/bin/shmem-mcp --root /Users/u/work
`

func TestStaleSelectsClaudeCodeServersFromBeforeTheInstall(t *testing.T) {
	now := time.Date(2026, 12, 23, 11, 40, 0, 0, time.UTC)
	exe := "/Users/u/.local/bin/shmem-mcp"
	got := Stale(ParsePS([]byte(psOut)), Criteria{
		UID:         501,
		Exe:         exe,
		InstalledAt: time.Date(2026, 12, 23, 7, 19, 0, 0, time.UTC),
		Now:         now,
		Resolve: func(argv0 string) string {
			if argv0 == "shmem-mcp" {
				return exe
			}
			return argv0
		},
	})
	// 31337 and 90001: Claude Code's (native and npm), started yesterday.
	// Not 40001 (started after the install), 50001 (Codex's), 60001 (an
	// HTTP service), 70001 (another user's), 80001 (another install).
	if want := []int{31337, 90001}; !slices.Equal(got, want) {
		t.Fatalf("Stale = %v, want %v", got, want)
	}
}

func TestStaleSkipsAServerStartedInTheInstallSecond(t *testing.T) {
	installed := time.Date(2026, 12, 23, 7, 19, 0, 0, time.UTC)
	procs := ParsePS([]byte("10 9 501 00:01 shmem-mcp\n9 1 501 10:00 claude\n"))
	c := Criteria{UID: 501, Exe: "x", InstalledAt: installed, Now: installed.Add(2 * time.Second), Resolve: func(string) string { return "x" }}
	if got := Stale(procs, c); len(got) != 0 {
		t.Fatalf("a server started a second before the install time was selected: %v", got)
	}
	c.Now = installed.Add(10 * time.Second)
	procs = ParsePS([]byte("10 9 501 00:30 shmem-mcp\n9 1 501 10:00 claude\n"))
	if got := Stale(procs, c); !slices.Equal(got, []int{10}) {
		t.Fatalf("Stale = %v, want [10]", got)
	}
}

func TestStdioServer(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, true},
		{[]string{"--root", "/x"}, true},
		{[]string{"--transport", "stdio"}, true},
		{[]string{"-transport=stdio"}, true},
		{[]string{"--transport", "sse"}, false},
		{[]string{"--transport=streamable-http"}, false},
		{[]string{"--port", "9000"}, false},
		{[]string{"-host=0.0.0.0"}, false},
	} {
		if got := stdioServer(tc.args); got != tc.want {
			t.Errorf("stdioServer(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestNeedsRestart(t *testing.T) {
	for prev, want := range map[string]bool{
		"":                    true, // the check is new: the previous build predates the fix
		"0.3.57":              true,
		"0.3.58-11-g7d66d8a5": true,
		"0.3.59":              false,
		"v0.4.0":              false,
	} {
		if got := needsRestart(prev); got != want {
			t.Errorf("needsRestart(%q) = %v, want %v", prev, got, want)
		}
	}
}

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", stateFileName)
	st := State{Version: "0.3.59", At: time.Unix(1700000000, 0).UTC(), Restarted: 3}
	if err := writeState(path, st); err != nil {
		t.Fatal(err)
	}
	got, err := readState(path)
	if err != nil || got != st {
		t.Fatalf("readState = %+v, %v; want %+v", got, err, st)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

// stubInstall makes this binary installed at self and the shmem-mcp
// beside it at mcp.
func stubInstall(t *testing.T, self, mcp time.Time) {
	t.Helper()
	prevServer, prevSelf := installedServerFunc, selfInstalledFunc
	installedServerFunc = func() (string, time.Time, bool) { return "/nonexistent/shmem-mcp", mcp, true }
	selfInstalledFunc = func() time.Time { return self }
	t.Cleanup(func() { installedServerFunc, selfInstalledFunc = prevServer, prevSelf })
}

// defaultRoot gives the test a home directory with no SHMEM_ROOT set, so
// the state file is the one under its ~/.shmem.
func defaultRoot(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", "")
	return home
}

// A CLI run against another root keeps its state there. A newer build
// in a sandbox must not leave its version where the installed release
// reads its own: the release's next upgrade would take that for the
// version it is upgrading from, and skip the restart.
func TestStateFollowsTheRoot(t *testing.T) {
	home := defaultRoot(t)
	t.Setenv(OptOutEnv, "")
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	stubInstall(t, time.Now().Add(-time.Minute), time.Now())
	inRoot := filepath.Join(root, stateFileName)
	if err := writeState(inRoot, State{Version: "0.3.59"}); err != nil {
		t.Fatal(err)
	}
	MaybeRestart("0.3.61")
	if st, _ := readState(inRoot); st.Version != "0.3.61" {
		t.Fatalf("state in the root = %+v, want version 0.3.61", st)
	}
	if st, ok := LastRun(); !ok || st.Version != "0.3.61" {
		t.Fatalf("LastRun under the root = %+v, %v", st, ok)
	}
	NoteInstalled("0.3.58")
	if st, _ := readState(inRoot); st.Version != "0.3.58" {
		t.Fatalf("a downgrade was not recorded in the root: %+v", st)
	}

	if _, err := os.Stat(filepath.Join(home, ".shmem", stateFileName)); err == nil {
		t.Fatal("a run under another root wrote the default root's state file")
	}
	t.Setenv("SHMEM_ROOT", "")
	if st, ok := LastRun(); ok {
		t.Fatalf("the default root reports a run it did not make: %+v", st)
	}
}

// countScans replaces the process listing with an empty one and returns
// how many times it was read.
func countScans(t *testing.T) *int {
	t.Helper()
	n := new(int)
	prev := listProcesses
	listProcesses = func() ([]byte, error) { *n++; return nil, nil }
	t.Cleanup(func() { listProcesses = prev })
	return n
}

// A root's first run is not an upgrade from before the fix when ~/.shmem
// shows a fixed release has already run. A scan there would stop servers
// that have nothing wrong with them.
func TestFirstRunInARootGoesByTheDefaultRootsRecord(t *testing.T) {
	home := defaultRoot(t)
	t.Setenv(OptOutEnv, "")
	stubInstall(t, time.Now().Add(-time.Minute), time.Now())
	scans := countScans(t)
	homePath := filepath.Join(home, ".shmem", stateFileName)
	recorded := State{Version: "0.3.60", At: time.Now().Add(-time.Hour).UTC().Truncate(time.Second)}
	if err := writeState(homePath, recorded); err != nil {
		t.Fatal(err)
	}

	// The same version: nothing to do, nothing to record.
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	MaybeRestart("0.3.60")
	if _, err := os.Stat(filepath.Join(root, stateFileName)); err == nil || *scans != 0 {
		t.Fatalf("a run of the recorded version wrote state or scanned (scans=%d)", *scans)
	}

	// A newer one, from a fixed release: recorded in the root, no scan.
	MaybeRestart("0.3.61")
	if *scans != 0 {
		t.Fatalf("scanned %d times in a root whose machine already ran a fixed release", *scans)
	}
	if st, _ := readState(filepath.Join(root, stateFileName)); st.Version != "0.3.61" {
		t.Fatalf("state in the root = %+v, want version 0.3.61", st)
	}
	if st, _ := readState(homePath); st != recorded {
		t.Fatalf("the default root's record changed: %+v", st)
	}

	// With no record anywhere, the first run still scans: the previous
	// release may predate the check.
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := os.Remove(homePath); err != nil {
		t.Fatal(err)
	}
	MaybeRestart("0.3.61")
	if *scans != 1 {
		t.Fatalf("scans = %d with no record in either root, want 1", *scans)
	}
}

// `shmem upgrade --version` notes a downgrade under the terminal's root,
// often the default one. Hooks installed for another root must see it, or
// the next upgrade skips the servers the old release left running.
func TestDowngradeNotedInTheDefaultRootReachesAnotherRoot(t *testing.T) {
	defaultRoot(t)
	t.Setenv(OptOutEnv, "")
	stubInstall(t, time.Now().Add(-time.Minute), time.Now())
	scans := countScans(t)

	root := t.TempDir()
	inRoot := filepath.Join(root, stateFileName)
	if err := writeState(inRoot, State{Version: "0.3.62", At: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	NoteInstalled("0.3.55") // from a terminal with no SHMEM_ROOT

	t.Setenv("SHMEM_ROOT", root)
	if st, ok := LastRun(); !ok || st.Version != "0.3.55" {
		t.Fatalf("LastRun = %+v, %v; want the downgrade to 0.3.55", st, ok)
	}
	MaybeRestart("0.3.63")
	if *scans != 1 {
		t.Fatalf("scans = %d after an upgrade from a noted downgrade, want 1", *scans)
	}
	if st, _ := readState(inRoot); st.Version != "0.3.63" {
		t.Fatalf("state in the root = %+v, want version 0.3.63", st)
	}
	// The root's record is now the newer one.
	MaybeRestart("0.3.63")
	if *scans != 1 {
		t.Fatalf("scanned again for the same version (scans=%d)", *scans)
	}
}

func TestMaybeRestartWaitsForShmemMCPMidUpgrade(t *testing.T) {
	home := defaultRoot(t)
	t.Setenv(OptOutEnv, "")
	path := filepath.Join(home, ".shmem", stateFileName)
	now := time.Now()
	// shmem is in place; the old shmem-mcp beside it isn't replaced yet.
	stubInstall(t, now, now.Add(-time.Hour))
	MaybeRestart("0.3.60")
	if _, err := readState(path); err == nil {
		t.Fatal("claimed the version before shmem-mcp was installed")
	}
	// Once it lands, the next run claims it.
	stubInstall(t, now, now.Add(time.Second))
	MaybeRestart("0.3.60")
	if st, _ := readState(path); st.Version != "0.3.60" {
		t.Fatalf("state = %+v", st)
	}
}

func TestNoteInstalledRecordsOnlyOldBuilds(t *testing.T) {
	home := defaultRoot(t)
	path := filepath.Join(home, ".shmem", stateFileName)
	if err := writeState(path, State{Version: "0.3.60"}); err != nil {
		t.Fatal(err)
	}
	NoteInstalled("v0.3.60")
	NoteInstalled("0.3.61")
	if st, _ := readState(path); st.Version != "0.3.60" {
		t.Fatalf("an install of a fixed build was recorded: %+v", st)
	}
	NoteInstalled("v0.3.58")
	st, _ := readState(path)
	if st.Version != "0.3.58" || !needsRestart(st.Version) {
		t.Fatalf("a downgrade below %s left %+v; the next upgrade would skip the scan", FixedIn, st)
	}
}

func TestMaybeRestartRunsOncePerVersion(t *testing.T) {
	home := defaultRoot(t)
	t.Setenv(OptOutEnv, "")
	path := filepath.Join(home, ".shmem", stateFileName)
	stubInstall(t, time.Now().Add(-time.Minute), time.Now())
	// From a fixed release there is nothing to scan; the version is
	// still recorded, so the next run returns after one read.
	if err := writeState(path, State{Version: "0.3.59"}); err != nil {
		t.Fatal(err)
	}
	MaybeRestart("0.3.60")
	st, err := readState(path)
	if err != nil || st.Version != "0.3.60" || st.Restarted != 0 {
		t.Fatalf("state after the run = %+v, %v", st, err)
	}

	t.Setenv(OptOutEnv, "1")
	MaybeRestart("0.3.61")
	if st, _ := readState(path); st.Version != "0.3.60" {
		t.Fatalf("ran with %s set: %+v", OptOutEnv, st)
	}
}
