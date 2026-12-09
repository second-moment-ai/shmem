package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
)

// fakeIndexBuildJobs points the scheduled build's job files at a fresh
// temporary home and records the launchctl or systemctl commands, which
// fail when fail is set. It skips the test where there is no scheduler.
func fakeIndexBuildJobs(t *testing.T, fail bool) *[]string {
	t.Helper()
	if indexBuildScheduler == nil {
		t.Skip("no index build scheduler on this platform")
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
		if fail {
			return errors.New("unavailable")
		}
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

// deferScheduled makes a store with a build left and installs the job
// for it, as an earlier version's "later" answer did; it returns the
// store's path and the line telling the user when it runs.
func deferScheduled(t *testing.T) (string, string) {
	t.Helper()
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	when, err := scheduleIndexBuild(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !indexBuildJobInstalled(dbPath) {
		t.Fatal("scheduleIndexBuild installed no job")
	}
	return dbPath, when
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
	fakeIndexBuildJobs(t, false)
	dbPath, when := deferScheduled(t)
	if when != indexBuildScheduledLine {
		t.Errorf("scheduleIndexBuild says %q, want %q", when, indexBuildScheduledLine)
	}
	data, err := os.ReadFile(indexBuildJobFiles()[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"admin", "index-build", indexBuildScheduledFlag, indexBuildEnvEntry("SHMEM_DB_PATH", dbPath)} {
		if !strings.Contains(string(data), want) {
			t.Errorf("job lacks %q:\n%s", want, data)
		}
	}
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
			if _, err := scheduleIndexBuild(dbPath); err != nil {
				return err
			}
			return runIndexBuild(io.Discard, dbPath, indexBuildOpts{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fakeIndexBuildJobs(t, false)
			dbPath, _ := deferScheduled(t)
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
	fakeIndexBuildJobs(t, false)
	dbPath, _ := deferScheduled(t)
	other := indexBuildStore(t)
	indexBuildUnschedule(other)
	if !indexBuildJobInstalled(dbPath) {
		t.Error("another store's build removed the job")
	}
}

// An install or upgrade that finds ranking turned off removes a job
// scheduled before, which wouldn't see the change and would build.
func TestIndexBuildJob_RemovedWhenRankingTurnedOff(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath, _ := deferScheduled(t)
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
	cmds := fakeIndexBuildJobs(t, false)
	indexBuildUnschedule(indexBuildStore(t))
	if len(*cmds) != 0 {
		t.Errorf("ran %q with no job installed", *cmds)
	}
}

// When the scheduler can't load the job, no job file is left behind.
func TestIndexBuildJob_SchedulerFailsFallsBack(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, true)
	dbPath := indexBuildStore(t)
	if _, err := scheduleIndexBuild(dbPath); err == nil {
		t.Error("scheduleIndexBuild succeeded with the scheduler failing")
	}
	if len(*cmds) == 0 {
		t.Fatal("the scheduler ran nothing")
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job files left after a failed load: %v", left)
	}
}

// The job builds only between 1:00 and 6:00: at 9:00 (a machine that
// woke in the morning) it does nothing and stays; at 2:00 it builds
// without asking, however long the estimate, and removes itself.
func TestRunScheduledIndexBuild_Window(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath, _ := deferScheduled(t)
	spawned := fakeIndexBuild(t, 20*time.Hour, false)

	fakeClock(t, 9)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if e, _ := buildLeft(t, dbPath); e.Empty() || !indexBuildJobInstalled(dbPath) {
		t.Errorf("at 9:00: left %+v, job %v; want untouched", e, indexBuildJobInstalled(dbPath))
	}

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

func TestInIndexBuildWindow(t *testing.T) {
	for h, want := range map[int]bool{0: false, 1: true, 2: true, 3: true, 5: true, 6: false, 9: false, 23: false} {
		if got := inIndexBuildWindow(time.Date(2026, 1, 1, h, 30, 0, 0, time.Local)); got != want {
			t.Errorf("%d:30: %v, want %v", h, got, want)
		}
	}
}

// A scheduled run after a never only removes the job; nothing is built.
func TestRunScheduledIndexBuild_NeverRemovesJob(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath, _ := deferScheduled(t)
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

// The job always names its store by absolute path, the default store
// too, so one root's default store is not taken for another's.
func TestIndexBuildJobEnv(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	def := filepath.Join(root, "db")
	env := indexBuildJobEnv(def)
	if len(env) != 2 || env[0] != [2]string{"SHMEM_ROOT", root} || env[1] != [2]string{"SHMEM_DB_PATH", def} {
		t.Errorf("default store: env %v, want SHMEM_ROOT and SHMEM_DB_PATH", env)
	}
	content := indexBuildEnvEntry("SHMEM_DB_PATH", def)
	if indexBuildJobIsFor(content, filepath.Join(t.TempDir(), "db")) {
		t.Error("a job for one root's default store matched another's")
	}
}

// A relative store path is written absolute, and still matches.
func TestIndexBuildJobEnv_RelativePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	env := indexBuildJobEnv("mystore")
	abs, _ := filepath.Abs("mystore")
	if got := env[len(env)-1]; got != [2]string{"SHMEM_DB_PATH", abs} {
		t.Errorf("relative store: %v, want %s", got, abs)
	}
	if !indexBuildJobIsFor(indexBuildEnvEntry("SHMEM_DB_PATH", abs), "mystore") {
		t.Error("the relative path doesn't match its own job")
	}
}

// The job's flag is on the command, hidden.
func TestIndexBuildCmd_ScheduledFlagHidden(t *testing.T) {
	f := newIndexBuildCmd().Flags().Lookup(strings.TrimPrefix(indexBuildScheduledFlag, "--"))
	if f == nil || !f.Hidden {
		t.Errorf("--scheduled flag: %+v, want present and hidden", f)
	}
}
