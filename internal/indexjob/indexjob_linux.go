//go:build linux

package indexjob

import (
	"os"
	"path/filepath"
	"strings"
)

// On Linux the job is a systemd user timer and the oneshot service it
// starts, in $XDG_CONFIG_HOME/systemd/user.

const (
	serviceUnit = Label + ".service"
	timerUnit   = Label + ".timer"
)

// Files is the service unit, then the timer unit.
func Files() []string {
	cfg, err := ConfigDir()
	if err != nil || cfg == "" {
		return nil
	}
	dir := filepath.Join(cfg, "systemd", "user")
	return []string{filepath.Join(dir, serviceUnit), filepath.Join(dir, timerUnit)}
}

// EnvEntry is one environment variable as the service unit was written,
// quoted as one word (backslashes and double quotes escaped, % doubled):
// the job names its store with it (IsFor).
func EnvEntry(k, v string) string {
	s := k + "=" + v
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "%", "%%")
	return "Environment=\"" + s + "\"\n"
}

// removeJob disables the timer and deletes the units. It leaves the
// service alone: under the job itself, stopping it would stop this
// process. A timer not enabled is not an error.
func removeJob() error {
	files := Files()
	if len(files) == 0 {
		return nil
	}
	_ = RunCommand("systemctl", "--user", "disable", "--now", timerUnit)
	removeTimerStamp()
	var first error
	for _, f := range files {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) && first == nil {
			first = err
		}
	}
	_ = RunCommand("systemctl", "--user", "daemon-reload")
	return first
}

// TimerStampFile is where systemd records the timer's last run for
// Persistent=true: $XDG_DATA_HOME, or ~/.local/share, then
// systemd/timers/stamp-<timer>.
func TimerStampFile() string {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := HomeDir()
		if err != nil || home == "" {
			return ""
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "systemd", "timers", "stamp-"+timerUnit)
}

// removeTimerStamp deletes the timer's stamp, which systemd leaves
// behind when the timer goes.
func removeTimerStamp() {
	if f := TimerStampFile(); f != "" {
		_ = os.Remove(f)
	}
}
