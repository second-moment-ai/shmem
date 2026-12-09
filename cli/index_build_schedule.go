package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
)

// Earlier versions scheduled a deferred index build to start on its own
// at 3:00 at night, where the platform has a per-user scheduler: a launchd agent on
// macOS (index_build_schedule_darwin.go), a systemd user timer on Linux
// (index_build_schedule_linux.go). The job runs
// `shmem admin index-build --scheduled`, which builds only between 1:00
// and 6:00, so a machine that was asleep at 3:00 and wakes in the morning
// doesn't start a long build then; it tries again the next night. Once
// the build is done, by the job or any other path, or the user answers
// never, the job is removed. Elsewhere the build waits for the user,
// whom the hooks reminded daily. This version defers nothing, so it
// schedules no job: scheduleIndexBuild has no caller outside tests, and
// the install half goes in a follow-up (#417). A job an earlier version
// installed runs once more, builds what is left, and removes itself, and
// any build that finishes removes it too.

// indexBuildScheduler is scheduleIndexBuild where the platform has a
// per-user scheduler (macOS, Linux), nil elsewhere.
var indexBuildScheduler func(dbPath string) (string, error)

// indexBuildJobLabel names the job: the launchd label, and the systemd
// unit names' stem.
const indexBuildJobLabel = "ai.secondmoment.shmem.index-build"

// The hour the job starts, and the window a scheduled run builds in:
// [indexBuildWindowStart, indexBuildWindowEnd) local time.
const (
	indexBuildJobHour     = 3
	indexBuildWindowStart = 1
	indexBuildWindowEnd   = 6
)

// indexBuildScheduledFlag is the flag the job runs index-build with.
const indexBuildScheduledFlag = "--scheduled"

// indexBuildScheduledLine tells the user when a scheduled build runs.
var indexBuildScheduledLine = fmt.Sprintf("It will run on its own at %d:00 tonight (the machine must be awake, or it runs when it next wakes between %d:00 and %d:00). To run it now: %s",
	indexBuildJobHour, indexBuildWindowStart, indexBuildWindowEnd, indexBuildCmd)

// Seams for tests, which must never load a real launchd or systemd job
// or write to the real home directory: the command runner (launchctl,
// systemctl), the home and config directories the job files go in, the
// binary the job runs, and the clock a scheduled run checks.
var (
	indexBuildRunCommand = func(name string, args ...string) error {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	indexBuildHomeDir = os.UserHomeDir
	// indexBuildConfigDir is $XDG_CONFIG_HOME, or ~/.config.
	indexBuildConfigDir = func() (string, error) {
		if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
			return d, nil
		}
		home, err := indexBuildHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".config"), nil
	}
	// indexBuildExecutable is the path the job runs: the shmem on PATH
	// when it is this binary, so a package manager's stable link (which
	// an upgrade repoints) is kept rather than the versioned file behind
	// it, which a later upgrade may delete; otherwise the running binary.
	indexBuildExecutable = func() (string, error) {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		self, err := filepath.EvalSymlinks(exe)
		if err != nil {
			return "", err
		}
		if onPath, err := exec.LookPath("shmem"); err == nil {
			if abs, err := filepath.Abs(onPath); err == nil {
				if real, err := filepath.EvalSymlinks(abs); err == nil && real == self {
					return abs, nil
				}
			}
		}
		return exe, nil
	}
	indexBuildClock = time.Now
)

// indexBuildJobArgs is the job's command line.
func indexBuildJobArgs() ([]string, error) {
	exe, err := indexBuildExecutable()
	if err != nil {
		return nil, fmt.Errorf("find the shmem binary: %w", err)
	}
	return []string{exe, "admin", "index-build", indexBuildScheduledFlag}, nil
}

// indexBuildJobEnv is the environment the job needs to build dbPath's
// store: SHMEM_ROOT when set, and always SHMEM_DB_PATH, made absolute,
// since the job runs from another directory and the file names the
// store it builds (indexBuildJobIsFor).
func indexBuildJobEnv(dbPath string) [][2]string {
	var env [][2]string
	if root := os.Getenv("SHMEM_ROOT"); root != "" {
		env = append(env, [2]string{"SHMEM_ROOT", absDBPath(root)})
	}
	return append(env, [2]string{"SHMEM_DB_PATH", absDBPath(dbPath)})
}

// absDBPath is dbPath made absolute, or as given if that fails.
// SHMEM_ROOT goes through it too: the job runs from another directory.
func absDBPath(dbPath string) string {
	if abs, err := filepath.Abs(dbPath); err == nil {
		return abs
	}
	return dbPath
}

// scheduleIndexBuild installs the job for dbPath's store and returns the
// line telling the user when it runs. It is indexBuildScheduler on the
// platforms that have one.
func scheduleIndexBuild(dbPath string) (string, error) {
	if err := installIndexBuildJob(dbPath); err != nil {
		return "", err
	}
	return indexBuildScheduledLine, nil
}

// indexBuildJobInstalled reports whether the installed scheduled build
// job, if any, builds dbPath's store. There is one job per machine, so
// deferring a second store moves the job to it.
func indexBuildJobInstalled(dbPath string) bool {
	files := indexBuildJobFiles()
	if len(files) == 0 {
		return false
	}
	data, err := os.ReadFile(files[0])
	return err == nil && indexBuildJobIsFor(string(data), dbPath)
}

// indexBuildUnschedule removes the job that builds dbPath's store, once
// its build is done or turned off. It does nothing where there is no
// scheduler, when no job is installed, or when the job builds another
// store. Errors are ignored: a job left behind finds nothing to build
// and removes itself.
func indexBuildUnschedule(dbPath string) {
	if !indexBuildJobInstalled(dbPath) {
		return
	}
	_ = removeIndexBuildJob()
}

// indexBuildJobIsFor reports whether the job file content builds
// dbPath's store: it names the store's absolute path.
func indexBuildJobIsFor(content, dbPath string) bool {
	return strings.Contains(content, indexBuildEnvEntry("SHMEM_DB_PATH", absDBPath(dbPath)))
}

// inIndexBuildWindow reports whether a scheduled run may build at t.
func inIndexBuildWindow(t time.Time) bool {
	h := t.Hour()
	return h >= indexBuildWindowStart && h < indexBuildWindowEnd
}

// runScheduledIndexBuild is index-build --scheduled, what the job runs.
// Outside the night window it does nothing. Inside it, it builds
// whatever the estimate, without asking, then removes the job; with the
// build turned off or nothing left, it only removes the job. A build
// stopped early leaves the job for the next night. Its output goes
// nowhere a user reads, so it says little.
func runScheduledIndexBuild(w io.Writer, dbPath string) error {
	if !inIndexBuildWindow(indexBuildClock()) {
		return nil
	}
	factsDir := filepath.Join(dbPath, "facts")
	if _, err := os.Stat(filepath.Join(factsDir, "shmem.db")); err != nil {
		indexBuildUnschedule(dbPath)
		return nil
	}
	if _, other := ownedByOther(filepath.Join(factsDir, "shmem.db")); other {
		return nil
	}
	st, err := store.Open(factsDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	if st.ReadOnly() {
		return nil
	}
	if indexBuildOffReason(st) != "" {
		indexBuildUnschedule(dbPath)
		return nil
	}
	est, err := st.EstimateUpgrade(false)
	if err != nil {
		return err
	}
	if !est.Empty() {
		// launchd and systemd stop a job with SIGTERM: stop after the
		// current batch, keeping what it did.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		done, err := st.BuildRankIndex(ctx, nil)
		// Let go of SIGTERM before removing the job: under launchd that
		// removal stops this process, which must then exit.
		stop()
		if err != nil {
			return fmt.Errorf("index build: %w", err)
		}
		if !done {
			fmt.Fprintln(w, "Index build stopped before the end; it resumes the next night.")
			return nil
		}
		fmt.Fprintln(w, "Index build done.")
	}
	// Removing a launchd job stops it, and this is that job: close the
	// store first.
	st.Close()
	indexBuildUnschedule(dbPath)
	return nil
}
