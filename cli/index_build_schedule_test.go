package cli

import (
	"bytes"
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

// deferScheduled makes a store with a build left and defers it, as a
// "later" answer does, which schedules the job; it returns the store's
// path and the output.
func deferScheduled(t *testing.T) (string, string) {
	t.Helper()
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	fakeIndexBuild(t, 20*time.Minute, true, answerLater)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if !indexBuildJobInstalled(dbPath) {
		t.Fatalf("a later answer installed no job:\n%s", out.String())
	}
	return dbPath, out.String()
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

// A later answer schedules the job for the store and says when it runs,
// keeping the hook warning and the --never hint; the daily reminder says
// it is scheduled. Building now removes the job.
func TestIndexBuildJob_ScheduledThenRemovedOnBuild(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath, out := deferScheduled(t)
	for _, want := range []string{indexBuildScheduledLine, hookWarning, indexBuildCmd + " --never"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Run it when you can") {
		t.Errorf("scheduled, but the output still says to run it by hand:\n%s", out)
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
	notice := indexBuildNotice(store.UpgradeStatus{Deferred: true, Estimate: store.UpgradeEstimate{RankFacts: 1_000_000, RankPerFact: 150 * time.Microsecond}}, dbPath)
	if !strings.Contains(notice, "scheduled to run on its own at 3:00") || !strings.Contains(notice, indexBuildCmd) {
		t.Errorf("reminder with a job installed: %s", notice)
	}

	fakeIndexBuild(t, 20*time.Minute, true, answerNow)
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job left after the build: %v", left)
	}
}

// --yes and shmem admin embed finishing the build remove the job too, as
// does a never, from the question or --never.
func TestIndexBuildJob_RemovedOtherWays(t *testing.T) {
	for name, finish := range map[string]func(t *testing.T, dbPath string) error{
		"--yes": func(t *testing.T, dbPath string) error {
			return runIndexBuild(io.Discard, dbPath, indexBuildOpts{yes: true})
		},
		"embed": func(t *testing.T, dbPath string) error { return runRankIndex(io.Discard, dbPath) },
		"--never": func(t *testing.T, dbPath string) error {
			return neverIndexBuild(io.Discard, dbPath)
		},
		"never answer": func(t *testing.T, dbPath string) error {
			fakeIndexBuild(t, 20*time.Minute, true, answerNever)
			return runIndexBuild(io.Discard, dbPath, indexBuildOpts{})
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
	// Nor does that store's reminder say a build is scheduled for it.
	notice := indexBuildNotice(store.UpgradeStatus{Deferred: true, Estimate: store.UpgradeEstimate{RankFacts: 1_000_000, RankPerFact: 150 * time.Microsecond}}, other)
	if strings.Contains(notice, "scheduled") || !strings.Contains(notice, "To run it") {
		t.Errorf("reminder for a store the job doesn't build: %s", notice)
	}
}

// With both ranking stages off, a later answer schedules nothing: the
// job wouldn't see the shell's settings and would build anyway.
func TestIndexBuildJob_NotScheduledWhenRankingOff(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	t.Setenv(qa.RerankEnv, "off")
	t.Setenv(qa.IdentLinksEnv, "off")
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	fakeIndexBuild(t, 20*time.Minute, true, answerLater)
	var out bytes.Buffer
	if err := deferIndexBuildFor(t, &out, dbPath); err != nil {
		t.Fatal(err)
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job scheduled with ranking off: %v", left)
	}
	if !strings.Contains(out.String(), "Run it when you can") {
		t.Errorf("output lacks the manual command:\n%s", out.String())
	}
}

// An install or upgrade that finds ranking turned off removes a job
// scheduled before, which wouldn't see the change and would build.
func TestIndexBuildJob_RemovedWhenRankingTurnedOff(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath, _ := deferScheduled(t)
	t.Setenv(qa.RerankEnv, "off")
	t.Setenv(qa.IdentLinksEnv, "off")
	if err := runIndexBuild(io.Discard, dbPath, indexBuildOpts{auto: true}); err != nil {
		t.Fatal(err)
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job left after ranking was turned off: %v", left)
	}
}

// deferIndexBuildFor defers dbPath's build as a later answer does.
func deferIndexBuildFor(t *testing.T, w io.Writer, dbPath string) error {
	t.Helper()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	return deferIndexBuild(w, st, dbPath, indexBuildOpts{}, "")
}

// With no job installed, removing it runs nothing.
func TestIndexBuildUnschedule_NoneInstalled(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, false)
	indexBuildUnschedule(indexBuildStore(t))
	if len(*cmds) != 0 {
		t.Errorf("ran %q with no job installed", *cmds)
	}
}

// When the scheduler can't load the job, the build is deferred as where
// there is none: the reminder text, and no job file left behind.
func TestIndexBuildJob_SchedulerFailsFallsBack(t *testing.T) {
	cmds := fakeIndexBuildJobs(t, true)
	dbPath := indexBuildStore(t)
	rewindRankIndex(t, dbPath)
	fakeIndexBuild(t, 20*time.Minute, true, answerLater)
	var out bytes.Buffer
	if err := runIndexBuild(&out, dbPath, indexBuildOpts{}); err != nil {
		t.Fatal(err)
	}
	if len(*cmds) == 0 {
		t.Fatal("the scheduler ran nothing")
	}
	for _, want := range []string{"Run it when you can", indexBuildCmd, "remind you", "turns that off"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), indexBuildScheduledLine) {
		t.Errorf("output says it is scheduled:\n%s", out.String())
	}
	if left := jobFilesLeft(); len(left) != 0 {
		t.Errorf("job files left after a failed load: %v", left)
	}
	if deferred, e := deferredState(t, dbPath); !deferred || e.Empty() {
		t.Errorf("deferred %v, left %+v; want deferred", deferred, e)
	}
}

// The job builds only between 1:00 and 6:00: at 9:00 (a machine that
// woke in the morning) it does nothing and stays; at 2:00 it builds
// without asking, however long the estimate, and removes itself.
func TestRunScheduledIndexBuild_Window(t *testing.T) {
	fakeIndexBuildJobs(t, false)
	dbPath, _ := deferScheduled(t)
	asked := fakeIndexBuild(t, 20*time.Hour, true, answerLater)

	fakeClock(t, 9)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if deferred, e := deferredState(t, dbPath); !deferred || e.Empty() || !indexBuildJobInstalled(dbPath) {
		t.Errorf("at 9:00: deferred %v, left %+v, job %v; want untouched", deferred, e, indexBuildJobInstalled(dbPath))
	}

	fakeClock(t, 2)
	if err := runScheduledIndexBuild(io.Discard, dbPath); err != nil {
		t.Fatal(err)
	}
	if deferred, e := deferredState(t, dbPath); deferred || !e.Empty() {
		t.Errorf("at 2:00: deferred %v, left %+v; want built", deferred, e)
	}
	if *asked != 0 {
		t.Errorf("the scheduled run asked %d times", *asked)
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
	if _, e := deferredState(t, dbPath); e.Empty() {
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
