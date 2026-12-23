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

func TestMaybeRestartRunsOncePerVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(OptOutEnv, "")
	path := filepath.Join(home, ".shmem", stateFileName)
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
