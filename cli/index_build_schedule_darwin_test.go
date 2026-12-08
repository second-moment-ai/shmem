//go:build darwin

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The launchd agent runs this binary's index-build --scheduled at 3:00,
// from ~/Library/LaunchAgents, loaded with launchctl bootstrap.
func TestIndexBuildJob_LaunchdAgent(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	home, _ := indexBuildHomeDir()
	dbPath, _ := deferScheduled(t)
	plist := filepath.Join(home, "Library", "LaunchAgents", "ai.secondmoment.shmem.index-build.plist")
	data, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := indexBuildExecutable()
	for _, want := range []string{
		"<key>Label</key>\n\t<string>ai.secondmoment.shmem.index-build</string>",
		"<array>\n\t\t<string>" + exe + "</string>\n\t\t<string>admin</string>\n\t\t<string>index-build</string>\n\t\t<string>--scheduled</string>\n\t</array>",
		"<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>SHMEM_DB_PATH</key>\n\t\t<string>" + dbPath + "</string>",
		"<key>StartCalendarInterval</key>\n\t<dict>\n\t\t<key>Hour</key>\n\t\t<integer>3</integer>\n\t\t<key>Minute</key>\n\t\t<integer>0</integer>",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("plist lacks %q:\n%s", want, data)
		}
	}
	if plutil, err := exec.LookPath("plutil"); err == nil {
		if out, err := exec.Command(plutil, "-lint", plist).CombinedOutput(); err != nil {
			t.Errorf("plutil -lint: %v: %s", err, out)
		}
	}
	if !filepath.IsAbs(exe) {
		t.Errorf("program %q is not absolute", exe)
	}
	bootstrap := fmt.Sprintf("launchctl bootstrap gui/%d %s", os.Getuid(), plist)
	if !strings.Contains(strings.Join(*cmds, "\n"), bootstrap) {
		t.Errorf("commands %q lack %q", *cmds, bootstrap)
	}

	*cmds = (*cmds)[:0]
	indexBuildUnschedule(dbPath)
	bootout := fmt.Sprintf("launchctl bootout gui/%d/ai.secondmoment.shmem.index-build", os.Getuid())
	if len(*cmds) != 1 || (*cmds)[0] != bootout {
		t.Errorf("removal ran %q, want %q", *cmds, bootout)
	}
	if _, err := os.Stat(plist); !os.IsNotExist(err) {
		t.Errorf("plist left after removal: %v", err)
	}
}

// When bootstrap fails, launchctl load -w is tried.
func TestIndexBuildJob_LaunchdLoadFallback(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	indexBuildRunCommand = func(name string, args ...string) error {
		*cmds = append(*cmds, name+" "+strings.Join(args, " "))
		if len(args) > 0 && args[0] == "bootstrap" {
			return errors.New("bootstrap failed")
		}
		return nil
	}
	deferScheduled(t)
	if !strings.Contains(strings.Join(*cmds, "\n"), "launchctl load -w ") {
		t.Errorf("commands %q, want load -w after bootstrap failed", *cmds)
	}
}

// A load that exits 0 having loaded nothing (print fails) is a failure:
// the plist goes, and the user is told to run the build by hand.
func TestIndexBuildJob_LaunchdLoadUnverified(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	indexBuildRunCommand = func(name string, args ...string) error {
		*cmds = append(*cmds, name+" "+strings.Join(args, " "))
		if len(args) > 0 && (args[0] == "bootstrap" || args[0] == "print") {
			return errors.New("failed")
		}
		return nil
	}
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	fakeIndexBuild(t, 20*time.Minute, true, answerLater)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("plist left after an unverified load: %v", left)
	}
	if !strings.Contains(out.String(), "Run it when you can") {
		t.Errorf("output lacks the manual command:\n%s", out.String())
	}
}
