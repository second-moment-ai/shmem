package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/indexjob/indexjobtest"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
)

// fakeIndexBuildJobs fakes the job files and scheduler of an earlier
// version (indexjobtest.Fake), and ranks on whatever the developer's
// shell says. It returns the launchctl or systemctl commands run.
func fakeIndexBuildJobs(t *testing.T) *[]string {
	t.Helper()
	_, cmds := indexjobtest.Fake(t)
	t.Setenv(qa.RerankEnv, "")
	t.Setenv(qa.IdentLinksEnv, "")
	return cmds
}

// fakeClock sets the clock a scheduled run reads to hour:00 today.
func fakeClock(t *testing.T, hour int) {
	t.Helper()
	prev := indexBuildClock
	t.Cleanup(func() { indexBuildClock = prev })
	now := time.Now()
	indexBuildClock = func() time.Time {
		return time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.Local)
	}
}

// deferScheduled makes a store with a build left and writes the job
// files an earlier version's "later" answer installed for it
// (indexjobtest.WriteLegacy), and the reminder stamp it kept; it returns
// the store's path.
func deferScheduled(t *testing.T) string {
	t.Helper()
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	indexjobtest.WriteLegacy(t, dbPath)
	if !indexjob.Installed(dbPath) {
		t.Fatal("the job an earlier version installed is not recognized")
	}
	if err := os.WriteFile(filepath.Join(dbPath, "facts", indexjob.RemindStamp), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// jobLeft is the job files left, and the store's reminder stamp if it is.
func jobLeft(dbPath string) []string {
	left := indexjobtest.Left()
	stamp := filepath.Join(dbPath, "facts", indexjob.RemindStamp)
	if _, err := os.Stat(stamp); err == nil {
		left = append(left, stamp)
	}
	return left
}

// A job an earlier version installed runs index-build --scheduled for its
// store. Building now removes it.
func TestIndexBuildJob_ScheduledThenRemovedOnBuild(t *testing.T) {
	fakeIndexBuildJobs(t)
	dbPath := deferScheduled(t)
	fakeIndexBuild(t, 20*time.Minute, true)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if left := jobLeft(dbPath); len(left) != 0 {
		t.Errorf("job left after the build: %v", left)
	}
}

// --yes and shmem admin embed finishing the build remove the job too, as
// do --never and a run that finds nothing left.
func TestIndexBuildJob_RemovedOtherWays(t *testing.T) {
	for name, finish := range map[string]func(t *testing.T, dbPath string) error{
		"--yes": func(t *testing.T, dbPath string) error {
			return runIndexBuild(io.Discard, dbPath, indexBuildOpts{yes: true})
		},
		"embed": func(t *testing.T, dbPath string) error { return runRankIndex(io.Discard, dbPath) },
		"--never": func(t *testing.T, dbPath string) error {
			return neverIndexBuild(io.Discard, dbPath)
		},
		"nothing left": func(t *testing.T, dbPath string) error {
			if err := runRankIndex(io.Discard, dbPath); err != nil {
				return err
			}
			// Put a job back, as one left behind would be.
			indexjobtest.WriteLegacy(t, dbPath)
			return runIndexBuild(io.Discard, dbPath, indexBuildOpts{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fakeIndexBuildJobs(t)
			dbPath := deferScheduled(t)
			if err := finish(t, dbPath); err != nil {
				t.Fatal(err)
			}
			if left := jobLeft(dbPath); len(left) != 0 {
				t.Errorf("job left: %v", left)
			}
		})
	}
}

// An install or upgrade that finds ranking turned off removes a job
// scheduled before, which wouldn't see the change and would build.
func TestIndexBuildJob_RemovedWhenRankingTurnedOff(t *testing.T) {
	fakeIndexBuildJobs(t)
	dbPath := deferScheduled(t)
	t.Setenv(qa.RerankEnv, "off")
	t.Setenv(qa.IdentLinksEnv, "off")
	fakeIndexBuild(t, 20*time.Minute, true)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if left := jobLeft(dbPath); len(left) != 0 {
		t.Errorf("job left after ranking was turned off: %v", left)
	}
}

// The job builds only between 1:00 and 6:00. At 9:00 (a Mac asleep at
// 3:00 runs it when it wakes) it builds nothing and removes itself, so
// it doesn't run every morning for nothing; the next write starts the
// background build. At 2:00 it builds without asking, however long the
// estimate, and removes itself.
func TestRunScheduledIndexBuild_Window(t *testing.T) {
	fakeIndexBuildJobs(t)
	dbPath := deferScheduled(t)
	spawned := fakeIndexBuild(t, 20*time.Hour, false)

	fakeClock(t, 9)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if e, _ := buildLeft(t, dbPath); e.Empty() || len(*spawned) != 0 {
		t.Errorf("at 9:00: left %+v, background builds %v; want nothing built here", e, *spawned)
	}
	if left := jobLeft(dbPath); len(left) != 0 {
		t.Errorf("job left after a run at 9:00: %v", left)
	}

	indexjobtest.WriteLegacy(t, dbPath)
	fakeClock(t, 2)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if e, _ := buildLeft(t, dbPath); !e.Empty() || len(*spawned) != 0 {
		t.Errorf("at 2:00: left %+v, background builds %v; want built in place", e, *spawned)
	}
	if left := jobLeft(dbPath); len(left) != 0 {
		t.Errorf("job left after the scheduled build: %v", left)
	}
}

// Upgrading from the version that installed the job starts the build in
// the background; that removes the job, which would only redo the
// background's work.
func TestIndexBuildJob_RemovedWhenBuildGoesToBackground(t *testing.T) {
	for name, o := range map[string]indexBuildOpts{
		"install or upgrade": {auto: true},
		"no terminal":        {},
	} {
		t.Run(name, func(t *testing.T) {
			fakeIndexBuildJobs(t)
			dbPath := deferScheduled(t)
			spawned := fakeIndexBuild(t, 20*time.Minute, false)
			if err := runIndexBuild(io.Discard, dbPath, o); err != nil {
				t.Fatal(err)
			}
			if len(*spawned) != 1 {
				t.Fatalf("background builds %v, want one", *spawned)
			}
			if left := jobLeft(dbPath); len(left) != 0 {
				t.Errorf("job left after starting the background build: %v", left)
			}
		})
	}
}

func TestInIndexBuildWindow(t *testing.T) {
	for h, want := range map[int]bool{0: false, 1: true, 2: true, 3: true, 5: true, 6: false, 9: false, 23: false} {
		if got := inIndexBuildWindow(time.Date(2026, 1, 1, h, 30, 0, 0, time.Local)); got != want {
			t.Errorf("%d:30: %v, want %v", h, got, want)
		}
	}
}

// A scheduled run after a never only removes the job; nothing is built.
func TestRunScheduledIndexBuild_NeverRemovesJob(t *testing.T) {
	fakeIndexBuildJobs(t)
	dbPath := deferScheduled(t)
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	err = st.SetRankBuildNever(true)
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	fakeClock(t, 3)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if e, _ := buildLeft(t, dbPath); e.Empty() {
		t.Error("built after never")
	}
	if left := jobLeft(dbPath); len(left) != 0 {
		t.Errorf("job left after never: %v", left)
	}
}

// The flag the job runs index-build with is still on the command, hidden.
func TestIndexBuildCmd_ScheduledFlagHidden(t *testing.T) {
	f := newIndexBuildCmd().Flags().Lookup("scheduled")
	if f == nil || !f.Hidden {
		t.Errorf("--scheduled flag: %+v, want present and hidden", f)
	}
}

// A store left with a build and a job by the version that deferred it,
// upgraded by a package manager rather than shmem upgrade: the first
// write starts the detached drain, which builds the store and, finding
// it fully indexed, removes the job and the reminder stamp.
func TestIndexBuildJob_RemovedWhenBackgroundBuildFinishes(t *testing.T) {
	cmds := fakeIndexBuildJobs(t)
	dbPath := deferScheduled(t)
	prev := store.RankDrainMaxLife
	store.RankDrainMaxLife = time.Minute
	t.Cleanup(func() { store.RankDrainMaxLife = prev })
	store.SetRankIndexedHook(indexjob.RemoveForFactsDir)
	t.Cleanup(func() { store.SetRankIndexedHook(nil) })
	facts, _ := filepath.Abs(filepath.Join(dbPath, "facts"))
	if err := store.DrainRankBackfill(facts); err != nil {
		t.Fatal(err)
	}
	if e, _ := buildLeft(t, dbPath); !e.Empty() {
		t.Fatalf("drain left %+v", e)
	}
	if left := jobLeft(dbPath); len(left) != 0 {
		t.Errorf("left after the background build: %v", left)
	}
	if len(*cmds) == 0 {
		t.Error("the job was not unloaded")
	}
}
