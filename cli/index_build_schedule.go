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
// at 3:00 at night, where the platform has a per-user scheduler: a
// launchd agent on macOS (index_build_schedule_darwin.go), a systemd user
// timer on Linux (index_build_schedule_linux.go). The job runs
// `shmem admin index-build --scheduled`, which builds only between 1:00
// and 6:00, so a machine that was asleep at 3:00 and wakes in the morning
// doesn't start a long build then; it tries again the next night. This
// version defers nothing and installs no job. What is left is removal: a
// job an earlier version installed runs once more, builds what is left,
// and removes itself, and any build that finishes, or the user answering
// never, removes it too.

// indexBuildJobLabel names the job: the launchd label, and the systemd
// unit names' stem.
const indexBuildJobLabel = "ai.secondmoment.shmem.index-build"

// The window a scheduled run builds in: [indexBuildWindowStart,
// indexBuildWindowEnd) local time.
const (
	indexBuildWindowStart = 1
	indexBuildWindowEnd   = 6
)

// Seams for tests, which must never touch a real launchd or systemd job
// or the real home directory: the command runner (launchctl, systemctl),
// the home and config directories the job files are in, and the clock a
// scheduled run checks.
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
	indexBuildClock = time.Now
)

// absDBPath is dbPath made absolute, or as given if that fails. A job
// names its store by absolute path.
func absDBPath(dbPath string) string {
	if abs, err := filepath.Abs(dbPath); err == nil {
		return abs
	}
	return dbPath
}

// indexBuildJobInstalled reports whether the installed scheduled build
// job, if any, builds dbPath's store. There is one job per machine, for
// the store deferred last.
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

// runScheduledIndexBuild is index-build --scheduled, what the job an
// earlier version installed runs. Outside the night window it only
// removes the job: a Mac asleep at 3:00 runs the job when it wakes, and
// would otherwise run it every morning for nothing. The next write
// starts the background build of whatever is left (see
// store.SetRankBackfillSpawner); a process started here would not
// outlive the job.
// Inside the window it builds whatever the estimate, without asking,
// then removes the job; with the build turned off or nothing left, it
// only removes the job. A build stopped early leaves the job for the
// next night. Its output goes nowhere a user reads, so it says little.
func runScheduledIndexBuild(w io.Writer, dbPath string) error {
	if !inIndexBuildWindow(indexBuildClock()) {
		indexBuildUnschedule(dbPath)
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
