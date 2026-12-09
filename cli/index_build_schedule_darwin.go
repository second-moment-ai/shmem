//go:build darwin

package cli

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
)

// On macOS an earlier version's scheduled build is a per-user launchd
// agent in ~/Library/LaunchAgents.

// indexBuildJobFiles is the agent's plist, or none without a home.
func indexBuildJobFiles() []string {
	home, err := indexBuildHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{filepath.Join(home, "Library", "LaunchAgents", indexBuildJobLabel+".plist")}
}

// launchdDomain is the current user's GUI domain.
func launchdDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func plistString(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return "<string>" + b.String() + "</string>"
}

// indexBuildEnvEntry is one environment variable as the plist was
// written: the job names its store with it (indexBuildJobIsFor).
func indexBuildEnvEntry(k, v string) string {
	return "\t\t<key>" + k + "</key>\n\t\t" + plistString(v) + "\n"
}

// removeIndexBuildJob deletes the agent's file, then unloads it. Under
// the job itself, unloading stops it, so the file goes first; a job not
// loaded is not an error.
func removeIndexBuildJob() error {
	files := indexBuildJobFiles()
	if len(files) == 0 {
		return nil
	}
	err := os.Remove(files[0])
	_ = indexBuildRunCommand("launchctl", "bootout", launchdDomain()+"/"+indexBuildJobLabel)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
