package cli

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
)

// fakeIndexBuildJobs points the scheduled build's job files at a fresh
// temporary home and records the launchctl or systemctl commands. It
// skips the test where earlier versions installed no job.
func fakeIndexBuildJobs(t *testing.T) *[]string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no index build job on this platform")
	}
	home := t.TempDir()
	// Ranking on whatever the developer's shell says, and the timer
	// stamp under the fake home.
	t.Setenv(qa.RerankEnv, "")
	t.Setenv(qa.IdentLinksEnv, "")
	t.Setenv("XDG_DATA_HOME", "")
	ph, pc, pr := indexBuildHomeDir, indexBuildConfigDir, indexBuildRunCommand
	t.Cleanup(func() { indexBuildHomeDir, indexBuildConfigDir, indexBuildRunCommand = ph, pc, pr })
	indexBuildHomeDir = func() (string, error) { return home, nil }
	indexBuildConfigDir = func() (string, error) { return filepath.Join(home, ".config"), nil }
	cmds := []string{}
	indexBuildRunCommand = func(name string, args ...string) error {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		return nil
	}
	return &cmds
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
// (writeLegacyIndexBuildJob); it returns the store's path.
func deferScheduled(t *testing.T) string {
	t.Helper()
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	writeLegacyIndexBuildJob(t, dbPath)
	if !indexBuildJobInstalled(dbPath) {
		t.Fatal("the job an earlier version installed is not recognized")
	}
	return dbPath
}

func jobFilesLeft() []string {
	var left []string
	for _, f := range indexBuildJobFiles() {
		if _, err := os.Stat(f); err == nil {
			left = append(left, f)
		}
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
	if left := jobFilesLeft(); len(left) != 0 {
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
			writeLegacyIndexBuildJob(t, dbPath)
			return runIndexBuild(io.Discard, dbPath, indexBuildOpts{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fakeIndexBuildJobs(t)
			dbPath := deferScheduled(t)
			if err := finish(t, dbPath); err != nil {
				t.Fatal(err)
			}
			if left := jobFilesLeft(); len(left) != 0 {
				t.Errorf("job left: %v", left)
			}
		})
	}
}

// A job for one store stays when another store's build finishes.
func TestIndexBuildJob_OtherStoreKept(t *testing.T) {
	fakeIndexBuildJobs(t)
	dbPath := deferScheduled(t)
	other := indexBuildStore(t)
	indexBuildUnschedule(other)
	if !indexBuildJobInstalled(dbPath) {
		t.Error("another store's build removed the job")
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
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job left after ranking was turned off: %v", left)
	}
}

// With no job installed, removing it runs nothing.
func TestIndexBuildUnschedule_NoneInstalled(t *testing.T) {
	cmds := fakeIndexBuildJobs(t)
	indexBuildUnschedule(indexBuildStore(t))
	if len(*cmds) != 0 {
		t.Errorf("ran %q with no job installed", *cmds)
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
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job left after a run at 9:00: %v", left)
	}

	writeLegacyIndexBuildJob(t, dbPath)
	fakeClock(t, 2)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if e, _ := buildLeft(t, dbPath); !e.Empty() || len(*spawned) != 0 {
		t.Errorf("at 2:00: left %+v, background builds %v; want built in place", e, *spawned)
	}
	if left := jobFilesLeft(); len(left) != 0 {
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
			if left := jobFilesLeft(); len(left) != 0 {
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
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job left after never: %v", left)
	}
}

// A job names its store by absolute path, the default store too, so
// one root's default store is not taken for another's, and a relative
// path matches the job for its absolute one.
func TestIndexBuildJobIsFor(t *testing.T) {
	def := filepath.Join(t.TempDir(), "db")
	content := indexBuildEnvEntry("SHMEM_DB_PATH", def)
	if !indexBuildJobIsFor(content, def) {
		t.Error("a job doesn't match its own store")
	}
	if indexBuildJobIsFor(content, filepath.Join(t.TempDir(), "db")) {
		t.Error("a job for one root's default store matched another's")
	}
	t.Chdir(t.TempDir())
	abs, _ := filepath.Abs("mystore")
	if !indexBuildJobIsFor(indexBuildEnvEntry("SHMEM_DB_PATH", abs), "mystore") {
		t.Error("a relative path doesn't match its own job")
	}
}

// The flag the job runs index-build with is still on the command, hidden.
func TestIndexBuildCmd_ScheduledFlagHidden(t *testing.T) {
	f := newIndexBuildCmd().Flags().Lookup("scheduled")
	if f == nil || !f.Hidden {
		t.Errorf("--scheduled flag: %+v, want present and hidden", f)
	}
}
