// Package indexjob removes the nightly index-build job an earlier
// version installed, and the reminder stamp that went with it.
//
// Earlier versions could defer a store's one-time index build and
// schedule it for 3:00 at night, where the platform has a per-user
// scheduler: a launchd agent on macOS (indexjob_darwin.go), a systemd
// user timer on Linux (indexjob_linux.go). The job runs
// `shmem admin index-build --scheduled`. They also kept a stamp file in
// the store's facts directory, the once-a-day limit of a reminder about
// the deferred build. This version defers nothing, schedules nothing and
// reminds of nothing: what is left is removal. A job left behind runs
// once more, builds what is left and removes itself; any build that
// finishes with the store fully indexed removes it first (Remove), and
// so does a background build that finds nothing left to index (see
// store.SetRankIndexedHook).
package indexjob

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Label names the job: the launchd label, and the systemd unit names'
// stem.
const Label = "ai.secondmoment.shmem.index-build"

// RemindStamp is the reminder's stamp, in the store's facts directory.
const RemindStamp = "index-build.reminded"

// Seams for tests, which must never touch a real launchd or systemd job
// or the real home directory: the command runner (launchctl, systemctl)
// and the home and config directories the job files are in.
var (
	RunCommand = func(name string, args ...string) error {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	HomeDir = os.UserHomeDir
	// ConfigDir is $XDG_CONFIG_HOME, or ~/.config.
	ConfigDir = func() (string, error) {
		if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
			return d, nil
		}
		home, err := HomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config"), nil
	}
)

// AbsDBPath is dbPath made absolute, or as given if that fails. A job
// names its store by absolute path.
func AbsDBPath(dbPath string) string {
	if abs, err := filepath.Abs(dbPath); err == nil {
		return abs
	}
	return dbPath
}

// Installed reports whether the installed job, if any, builds dbPath's
// store. There is one job per machine, for the store deferred last.
// Without one it costs a failed open of the job file.
func Installed(dbPath string) bool {
	files := Files()
	if len(files) == 0 {
		return false
	}
	data, err := os.ReadFile(files[0])
	return err == nil && IsFor(string(data), dbPath)
}

// IsFor reports whether the job file content builds dbPath's store: it
// names the store's absolute path.
func IsFor(content, dbPath string) bool {
	return strings.Contains(content, EnvEntry("SHMEM_DB_PATH", AbsDBPath(dbPath)))
}

// Remove removes the job that builds dbPath's store, and the store's
// reminder stamp, once its build is done or turned off. It leaves a job
// that builds another store, and runs nothing (no launchctl or
// systemctl) when no job file is there. Errors are ignored: a job left
// behind finds nothing to build and removes itself.
func Remove(dbPath string) {
	_ = os.Remove(filepath.Join(dbPath, "facts", RemindStamp))
	if !Installed(dbPath) {
		return
	}
	_ = removeJob()
}

// RemoveForFactsDir is Remove for the store whose facts directory is dir:
// the hook the CLI and shmem-mcp register with store.SetRankIndexedHook,
// so a background build that finds the store fully indexed removes its
// job. Without a job it costs one unlink of the stamp and one failed
// open of the job file; launchctl or systemctl runs only for a job that
// builds this store.
func RemoveForFactsDir(dir string) { Remove(filepath.Dir(dir)) }
