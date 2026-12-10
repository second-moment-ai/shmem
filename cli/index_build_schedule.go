package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/store"
)

// Earlier versions could defer a store's index build and schedule it
// for 3:00 at night: a launchd agent on macOS, a systemd user timer on
// Linux (see internal/indexjob). The job runs
// `shmem admin index-build --scheduled`, which builds only between 1:00
// and 6:00, so a machine that was asleep at 3:00 and wakes in the morning
// doesn't start a long build then. This version defers nothing and
// installs no job. A job an earlier version installed runs once more,
// builds what is left, and removes itself; a build that finishes, the
// background build finding nothing left, or the user answering never
// removes it first (indexjob.Remove).

// The window a scheduled run builds in: [indexBuildWindowStart,
// indexBuildWindowEnd) local time.
const (
	indexBuildWindowStart = 1
	indexBuildWindowEnd   = 6
)

// indexBuildClock is the clock a scheduled run checks; a var for tests.
var indexBuildClock = time.Now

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
		indexjob.Remove(dbPath)
		return nil
	}
	factsDir := filepath.Join(dbPath, "facts")
	if _, err := os.Stat(filepath.Join(factsDir, "shmem.db")); err != nil {
		indexjob.Remove(dbPath)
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
		indexjob.Remove(dbPath)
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
	indexjob.Remove(dbPath)
	return nil
}
