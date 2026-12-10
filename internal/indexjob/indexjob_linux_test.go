//go:build linux

package indexjob_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/indexjob/indexjobtest"
)

// Removing the job disables the timer first, then deletes both units and
// the timer's stamp, and reloads systemd's user manager.
func TestRemove_SystemdTimer(t *testing.T) {
	_, cmds := indexjobtest.Fake(t)
	dbPath := t.TempDir()
	indexjobtest.WriteLegacy(t, dbPath)
	stamp := indexjob.TimerStampFile()
	if err := os.MkdirAll(filepath.Dir(stamp), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	indexjob.Remove(dbPath)
	want := []string{
		"systemctl --user disable --now ai.secondmoment.shmem.index-build.timer",
		"systemctl --user daemon-reload",
	}
	if strings.Join(*cmds, "\n") != strings.Join(want, "\n") {
		t.Errorf("removal ran %q, want %q", *cmds, want)
	}
	if left := indexjobtest.Left(); len(left) != 0 {
		t.Errorf("units left after removal: %v", left)
	}
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Errorf("timer stamp left after removal: %v", err)
	}
}

// The environment entry is quoted as the unit was written.
func TestEnvEntry_Systemd(t *testing.T) {
	if got := indexjob.EnvEntry("SHMEM_DB_PATH", `/a b/"x"/50%/$HOME\`); got != `Environment="SHMEM_DB_PATH=/a b/\"x\"/50%%/$HOME\\"`+"\n" {
		t.Errorf("EnvEntry = %s", got)
	}
}
