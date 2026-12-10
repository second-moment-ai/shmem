//go:build darwin

package indexjob_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/indexjob/indexjobtest"
)

// Removing the agent deletes its plist from ~/Library/LaunchAgents, then
// unloads it with launchctl bootout.
func TestRemove_LaunchdAgent(t *testing.T) {
	home, cmds := indexjobtest.Fake(t)
	dbPath := t.TempDir()
	indexjobtest.WriteLegacy(t, dbPath)
	plist := filepath.Join(home, "Library", "LaunchAgents", "ai.secondmoment.shmem.index-build.plist")
	if _, err := os.Stat(plist); err != nil {
		t.Fatal(err)
	}
	indexjob.Remove(dbPath)
	bootout := fmt.Sprintf("launchctl bootout gui/%d/ai.secondmoment.shmem.index-build", os.Getuid())
	if len(*cmds) != 1 || (*cmds)[0] != bootout {
		t.Errorf("removal ran %q, want %q", *cmds, bootout)
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Errorf("plist left after removal: %v", err)
	}
}

// The environment entry is written as the plist was, XML-escaped.
func TestEnvEntry_Launchd(t *testing.T) {
	if got := indexjob.EnvEntry("SHMEM_DB_PATH", "/a&b <c>"); got != "\t\t<key>SHMEM_DB_PATH</key>\n\t\t<string>/a&amp;b &lt;c&gt;</string>\n" {
		t.Errorf("EnvEntry = %q", got)
	}
}
