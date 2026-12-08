//go:build linux

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The systemd user units run this binary's index-build --scheduled at
// 3:00 (or on the next boot after a missed run), enabled with systemctl
// --user.
func TestIndexBuildJob_SystemdTimer(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	cfg, _ := indexBuildConfigDir()
	dbPath, _ := deferScheduled(t)
	dir := filepath.Join(cfg, "systemd", "user")
	service, err := os.ReadFile(filepath.Join(dir, "ai.secondmoment.shmem.index-build.service"))
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := indexBuildExecutable()
	for _, want := range []string{
		"Type=oneshot\n",
		"ExecStart=\"" + exe + "\" \"admin\" \"index-build\" \"--scheduled\"\n",
		"Environment=\"SHMEM_DB_PATH=" + dbPath + "\"\n",
	} {
		if !strings.Contains(string(service), want) {
			t.Errorf("service lacks %q:\n%s", want, service)
		}
	}
	timer, err := os.ReadFile(filepath.Join(dir, "ai.secondmoment.shmem.index-build.timer"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"OnCalendar=*-*-* 03:00:00\n", "Persistent=true\n", "WantedBy=timers.target\n"} {
		if !strings.Contains(string(timer), want) {
			t.Errorf("timer lacks %q:\n%s", want, timer)
		}
	}
	got := strings.Join(*cmds, "\n")
	for _, want := range []string{"systemctl --user daemon-reload", "systemctl --user enable --now ai.secondmoment.shmem.index-build.timer"} {
		if !strings.Contains(got, want) {
			t.Errorf("commands %q lack %q", *cmds, want)
		}
	}

	*cmds = (*cmds)[:0]
	indexBuildUnschedule(dbPath)
	if len(*cmds) == 0 || (*cmds)[0] != "systemctl --user disable --now ai.secondmoment.shmem.index-build.timer" {
		t.Errorf("removal ran %q, want the timer disabled first", *cmds)
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("units left after removal: %v", left)
	}
}

func TestSystemdQuote(t *testing.T) {
	if got := systemdQuote(`/a b/"x"/50%/$HOME\`, true); got != `"/a b/\"x\"/50%%/$$HOME\\"` {
		t.Errorf("systemdQuote = %s", got)
	}
	if got := systemdQuote("A=$x", false); got != `"A=$x"` {
		t.Errorf("systemdQuote without variables = %s", got)
	}
}

// A timer stamp left by an earlier job is removed on install and on
// removal, so Persistent=true doesn't start the service at once.
func TestIndexBuildJob_SystemdStampRemoved(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	stamp := indexBuildTimerStampFile()
	if err := os.MkdirAll(filepath.Dir(stamp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deferScheduled(t)
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Errorf("stamp left after install: %v", err)
	}
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeIndexBuildJob(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Errorf("stamp left after removal: %v", err)
	}
}
