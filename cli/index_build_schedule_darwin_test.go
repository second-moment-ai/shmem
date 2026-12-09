//go:build darwin

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// writeLegacyIndexBuildJob writes the launchd agent an earlier version
// installed to build dbPath's store at 3:00, as it wrote it.
func writeLegacyIndexBuildJob(t *testing.T, dbPath string) {
	t.Helper()
	plist := indexBuildJobFiles()[0]
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>ai.secondmoment.shmem.index-build</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/local/bin/shmem</string>
		<string>admin</string>
		<string>index-build</string>
		<string>--scheduled</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>SHMEM_DB_PATH</key>
		` + plistString(absDBPath(dbPath)) + `
	</dict>
	<key>StartCalendarInterval</key>
	<dict>
		<key>Hour</key>
		<integer>3</integer>
		<key>Minute</key>
		<integer>0</integer>
	</dict>
</dict>
</plist>
`
	if err := os.WriteFile(plist, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Removing the agent deletes its plist from ~/Library/LaunchAgents, then
// unloads it with launchctl bootout.
func TestIndexBuildJob_LaunchdAgentRemoved(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	home, _ := indexBuildHomeDir()
	dbPath := deferScheduled(t)
	plist := filepath.Join(home, "Library", "LaunchAgents", "ai.secondmoment.shmem.index-build.plist")
	if _, err := os.Stat(plist); err != nil {
		t.Fatal(err)
	}
	indexBuildUnschedule(dbPath)
	bootout := fmt.Sprintf("launchctl bootout gui/%d/ai.secondmoment.shmem.index-build", os.Getuid())
	if len(*cmds) != 1 || (*cmds)[0] != bootout {
		t.Errorf("removal ran %q, want %q", *cmds, bootout)
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Errorf("plist left after removal: %v", err)
	}
}

// A store path with characters XML escapes still matches its job.
func TestIndexBuildJob_LaunchdEscapedPath(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath := filepath.Join(t.TempDir(), "a&b <c>")
	writeLegacyIndexBuildJob(t, dbPath)
	if !indexBuildJobInstalled(dbPath) {
		t.Error("the job for an escaped path is not recognized")
	}
}
