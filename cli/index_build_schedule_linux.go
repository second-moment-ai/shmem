//go:build linux

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// On Linux the scheduled build is a systemd user timer and the oneshot
// service it starts, in $XDG_CONFIG_HOME/systemd/user.

func init() { indexBuildScheduler = scheduleIndexBuild }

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

// systemdQuote quotes s as one word of a unit file setting: backslashes
// and double quotes escaped, % (specifiers) doubled, and, where the
// setting expands variables (ExecStart), $ doubled.
func systemdQuote(s string, expandsVars bool) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "%", "%%")
	if expandsVars {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return `"` + s + `"`
}

// indexBuildEnvEntry is one environment variable as the service unit
// writes it.
func indexBuildEnvEntry(k, v string) string {
	return "Environment=" + systemdQuote(k+"="+v, false) + "\n"
}

// indexBuildServiceFile is the oneshot service running args with env.
func indexBuildServiceFile(args []string, env [][2]string) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=shmem one-time index build\n\n[Service]\nType=oneshot\n")
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = systemdQuote(a, true)
	}
	b.WriteString("ExecStart=" + strings.Join(quoted, " ") + "\n")
	for _, kv := range env {
		b.WriteString(indexBuildEnvEntry(kv[0], kv[1]))
	}
	return b.String()
}

// indexBuildTimerFile starts the service at indexBuildJobHour:00, or,
// having missed that (the machine was off or asleep), when it can.
func indexBuildTimerFile() string {
	return fmt.Sprintf("[Unit]\nDescription=shmem one-time index build, at night\n\n[Timer]\nOnCalendar=*-*-* %02d:00:00\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n", indexBuildJobHour)
}

// installIndexBuildJob writes the units for dbPath's store and enables
// the timer. If systemd's user manager can't, the units are removed.
func installIndexBuildJob(dbPath string) error {
	files := indexBuildJobFiles()
	if len(files) == 0 {
		return fmt.Errorf("no config directory for systemd user units")
	}
	args, err := indexBuildJobArgs()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(files[0]), 0o755); err != nil {
		return err
	}
	cleanup := func() {
		_ = indexBuildRunCommand("systemctl", "--user", "disable", "--now", indexBuildTimerUnit)
		removeIndexBuildTimerStamp()
		for _, f := range files {
			_ = os.Remove(f)
		}
		_ = indexBuildRunCommand("systemctl", "--user", "daemon-reload")
	}
	if err := os.WriteFile(files[0], []byte(indexBuildServiceFile(args, indexBuildJobEnv(dbPath))), 0o644); err != nil {
		cleanup()
		return err
	}
	if err := os.WriteFile(files[1], []byte(indexBuildTimerFile()), 0o644); err != nil {
		cleanup()
		return err
	}
	if err := indexBuildRunCommand("systemctl", "--user", "daemon-reload"); err != nil {
		cleanup()
		return err
	}
	// A stamp left by an earlier job would make Persistent=true start
	// the service at once, as for a missed 3:00.
	removeIndexBuildTimerStamp()
	if err := indexBuildRunCommand("systemctl", "--user", "enable", "--now", indexBuildTimerUnit); err != nil {
		cleanup()
		return err
	}
	return nil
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

// removeIndexBuildTimerStamp deletes the timer's stamp, so a job
// installed later waits for the next 3:00 instead of starting at once.
func removeIndexBuildTimerStamp() {
	if f := indexBuildTimerStampFile(); f != "" {
		_ = os.Remove(f)
	}
}
