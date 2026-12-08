//go:build darwin

package cli

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// On macOS the scheduled build is a per-user launchd agent in
// ~/Library/LaunchAgents.

func init() { indexBuildScheduler = scheduleIndexBuild }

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

// indexBuildEnvEntry is one environment variable as the plist writes it.
func indexBuildEnvEntry(k, v string) string {
	return "\t\t<key>" + k + "</key>\n\t\t" + plistString(v) + "\n"
}

// indexBuildPlist is the agent's plist: run args at indexBuildJobHour:00
// with env.
func indexBuildPlist(args []string, env [][2]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	` + plistString(indexBuildJobLabel) + `
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range args {
		b.WriteString("\t\t" + plistString(a) + "\n")
	}
	b.WriteString("\t</array>\n")
	if len(env) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		for _, kv := range env {
			b.WriteString(indexBuildEnvEntry(kv[0], kv[1]))
		}
		b.WriteString("\t</dict>\n")
	}
	fmt.Fprintf(&b, `	<key>StartCalendarInterval</key>
	<dict>
		<key>Hour</key>
		<integer>%d</integer>
		<key>Minute</key>
		<integer>0</integer>
	</dict>
</dict>
</plist>
`, indexBuildJobHour)
	return b.String()
}

// installIndexBuildJob writes the agent for dbPath's store and loads it,
// replacing one already there. If it can't be loaded the file is removed.
func installIndexBuildJob(dbPath string) error {
	files := indexBuildJobFiles()
	if len(files) == 0 {
		return fmt.Errorf("no home directory for a launchd agent")
	}
	plist := files[0]
	args, err := indexBuildJobArgs()
	if err != nil {
		return err
	}
	// A job already loaded would make bootstrap fail.
	_ = indexBuildRunCommand("launchctl", "bootout", launchdDomain()+"/"+indexBuildJobLabel)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plist, []byte(indexBuildPlist(args, indexBuildJobEnv(dbPath))), 0o644); err != nil {
		return err
	}
	target := launchdDomain() + "/" + indexBuildJobLabel
	if err := indexBuildRunCommand("launchctl", "bootstrap", launchdDomain(), plist); err != nil {
		// The legacy load can exit 0 having loaded nothing: check that
		// the job is there.
		if indexBuildRunCommand("launchctl", "load", "-w", plist) != nil ||
			indexBuildRunCommand("launchctl", "print", target) != nil {
			_ = os.Remove(plist)
			return err
		}
	}
	return nil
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
