//go:build linux

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeLegacyIndexBuildJob writes the systemd user units an earlier
// version installed to build dbPath's store at 3:00, as it wrote them.
func writeLegacyIndexBuildJob(t *testing.T, dbPath string) {
	t.Helper()
	files := indexBuildJobFiles()
	if err := os.MkdirAll(filepath.Dir(files[0]), 0o755); err != nil {
		t.Fatal(err)
	}
	service := "[Unit]\nDescription=shmem one-time index build\n\n[Service]\nType=oneshot\n" +
		`ExecStart="/usr/local/bin/shmem" "admin" "index-build" "--scheduled"` + "\n" +
		indexBuildEnvEntry("SHMEM_DB_PATH", absDBPath(dbPath))
	timer := "[Unit]\nDescription=shmem one-time index build, at night\n\n[Timer]\nOnCalendar=*-*-* 03:00:00\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n"
	if err := os.WriteFile(files[0], []byte(service), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[1], []byte(timer), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Removing the job disables the timer first, then deletes both units and
// the timer's stamp, and reloads systemd's user manager.
func TestIndexBuildJob_SystemdTimerRemoved(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	dbPath := deferScheduled(t)
	stamp := indexBuildTimerStampFile()
	if err := os.MkdirAll(filepath.Dir(stamp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	indexBuildUnschedule(dbPath)
	want := []string{
		"systemctl --user disable --now ai.secondmoment.shmem.index-build.timer",
		"systemctl --user daemon-reload",
	}
	if strings.Join(*cmds, "\n") != strings.Join(want, "\n") {
		t.Errorf("removal ran %q, want %q", *cmds, want)
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("units left after removal: %v", left)
	}
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Errorf("stamp left after removal: %v", err)
	}
}

// The environment entry is quoted as the unit was written.
func TestIndexBuildEnvEntry_Systemd(t *testing.T) {
	if got := indexBuildEnvEntry("SHMEM_DB_PATH", `/a b/"x"/50%/$HOME\`); got != `Environment="SHMEM_DB_PATH=/a b/\"x\"/50%%/$HOME\\"`+"\n" {
		t.Errorf("indexBuildEnvEntry = %s", got)
	}
}
