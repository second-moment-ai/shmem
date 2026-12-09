//go:build linux

package cli

import (
	"os"
	"path/filepath"
	"strings"
)

// On Linux an earlier version's scheduled build is a systemd user timer
// and the oneshot service it starts, in $XDG_CONFIG_HOME/systemd/user.

const (
	indexBuildServiceUnit = indexBuildJobLabel + ".service"
	indexBuildTimerUnit   = indexBuildJobLabel + ".timer"
)

// indexBuildJobFiles is the service unit, then the timer unit.
func indexBuildJobFiles() []string {
	cfg, err := indexBuildConfigDir()
	if err != nil || cfg == "" {
		return nil
	}
	dir := filepath.Join(cfg, "systemd", "user")
	return []string{filepath.Join(dir, indexBuildServiceUnit), filepath.Join(dir, indexBuildTimerUnit)}
}

// indexBuildEnvEntry is one environment variable as the service unit
// was written, quoted as one word (backslashes and double quotes
// escaped, % doubled): the job names its store with it
// (indexBuildJobIsFor).
func indexBuildEnvEntry(k, v string) string {
	s := k + "=" + v
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "%", "%%")
	return "Environment=\"" + s + "\"\n"
}

// removeIndexBuildJob disables the timer and deletes the units. It leaves
// the service alone: under the job itself, stopping it would stop this
// process. A timer not enabled is not an error.
func removeIndexBuildJob() error {
	files := indexBuildJobFiles()
	if len(files) == 0 {
		return nil
	}
	_ = indexBuildRunCommand("systemctl", "--user", "disable", "--now", indexBuildTimerUnit)
	removeIndexBuildTimerStamp()
	var first error
	for _, f := range files {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) && first == nil {
			first = err
		}
	}
	_ = indexBuildRunCommand("systemctl", "--user", "daemon-reload")
	return first
}

// indexBuildTimerStampFile is where systemd records the timer's last
// run for Persistent=true: $XDG_DATA_HOME, or ~/.local/share, then
// systemd/timers/stamp-<timer>.
func indexBuildTimerStampFile() string {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := indexBuildHomeDir()
		if err != nil || home == "" {
			return ""
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "systemd", "timers", "stamp-"+indexBuildTimerUnit)
}

// removeIndexBuildTimerStamp deletes the timer's stamp, which systemd
// leaves behind when the timer goes.
func removeIndexBuildTimerStamp() {
	if f := indexBuildTimerStampFile(); f != "" {
		_ = os.Remove(f)
	}
}
