package cli

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// scopedMachine puts this machine in scoped mode with listed on its
// list, each in a folder of its own.
func scopedMachine(t *testing.T, listed ...string) {
	t.Helper()
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	for _, p := range listed {
		if err := scope.Add(p, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
}

func accountCounts(t *testing.T) map[string]int {
	t.Helper()
	var remote projectCounts
	if _, _, err := callRemoteToolStructured(context.Background(), "list_project_counts", nil, &remote); err != nil {
		t.Fatal(err)
	}
	return remote.Counts
}

// defaultMachineUploads signs in a machine in the default mode and
// uploads perProject to the account.
func defaultMachineUploads(t *testing.T, iss *oidctest.Issuer, base string, perProject map[string]int) {
	t.Helper()
	seedProjects(t, "dana@laptop", perProject)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
		t.Fatal(err)
	}
}

// On a scoped machine the list says what syncs: with nobody to ask,
// the listed projects upload, the rest stay here without being marked,
// and later memory follows the same rule.
func TestScopedSync_LoginUploadsOnlyListed(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 2, "old-job": 3, "work": 1})
	scopedMachine(t, "work")
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := loginHere(t, base, loginOptions{})
	if strings.Contains(out, "old-job") {
		t.Errorf("login named a project that isn't on the list:\n%s", out)
	}
	if projects.IsLocalOnly("old-job") || projects.IsLocalOnly("work") {
		t.Errorf("local-only marks = %v; want none", projects.LocalOnlyProjects())
	}

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, closer := openHostedSyncFor(memDB, "")
	if synced == nil {
		t.Fatal("no hosted sync")
	}
	for _, p := range []string{"old-job", "work", "fresh", ""} {
		if _, err := synced.InsertFact(types.Fact{Content: "new in " + p, Source: types.SourceUser, CallerUser: "dana@laptop", Project: p}); err != nil {
			t.Fatal(err)
		}
	}
	closer()
	memDB.Close()

	got := accountCounts(t)
	if got["work"] != 2 || len(projects.FoldCounts(got)) != 1 {
		t.Errorf("account = %v; want only work's 2", got)
	}

	// Naming an unlisted project doesn't push it either.
	if err := runPushAll("", 100, 4, []string{"old-job"}); err != nil {
		t.Fatal(err)
	}
	if got := accountCounts(t); got["old-job"] != 0 {
		t.Errorf("account = %v; an unlisted project was pushed by name", got)
	}
}

// --sync all on a scoped machine means every listed project.
func TestScopedSync_SyncAllMeansListed(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"old-job": 3, "work": 1, "api": 2})
	scopedMachine(t, "work", "api")
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{Sync: syncAll})
	if got := accountCounts(t); got["work"] != 1 || got["api"] != 2 || got["old-job"] != 0 {
		t.Errorf("account = %v; want work 1, api 2, no old-job", got)
	}
}

// A second machine in scoped mode downloads only the projects on its
// list, however much the account holds.
func TestScopedSync_LoginDownloadsOnlyListed(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	defaultMachineUploads(t, iss, base, map[string]int{"": 1, "old-job": 3, "work": 2})

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@agent", 0)
	scopedMachine(t, "work")
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})

	counts, err := localProjectCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["work"] != 2 || len(counts) != 1 {
		t.Errorf("this machine = %v; want only work's 2", counts)
	}
}

// With nothing on the list a sign-in downloads nothing and names what
// the account holds; adding a project then brings that project down.
func TestScopedSync_EmptyListThenInit(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	defaultMachineUploads(t, iss, base, map[string]int{"old-job": 3, "work": 2})

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@agent", 0)
	scopedMachine(t)
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	out := loginHere(t, base, loginOptions{})
	if !strings.Contains(out, "nothing downloaded: this machine takes only the projects you add. Your account has old-job, work.") {
		t.Errorf("output:\n%s", out)
	}
	if counts, err := localProjectCounts(); err != nil || len(counts) != 0 {
		t.Fatalf("this machine after login = %v, %v; want nothing", counts, err)
	}

	if err := scope.Add("work", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() { syncAddedProject("work") })
	counts, err := localProjectCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["work"] != 2 || len(counts) != 1 {
		t.Errorf("this machine after adding work = %v; want only work's 2", counts)
	}
}

// A project added while signed in uploads what this machine already
// holds in it.
func TestScopedSync_AddedProjectUploads(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2, "api": 3})
	scopedMachine(t, "work")
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})
	if got := accountCounts(t); got["api"] != 0 {
		t.Fatalf("account = %v; api isn't on the list yet", got)
	}

	if err := scope.Add("api", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() { syncAddedProject("api") })
	if got := accountCounts(t); got["api"] != 3 || got["work"] != 2 {
		t.Errorf("account = %v; want work 2, api 3", got)
	}
}

// At a terminal the listed projects are shown, and Enter syncs them
// all; picking leaves the others captured here and not synced.
func TestScopedSync_QuestionDefaultsToListed(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"old-job": 3, "work": 1, "api": 2})
	scopedMachine(t, "work", "api")
	answerSync(t, "\n")
	approveWhenAsked(t, iss, "dana@example.com")
	out := loginHere(t, base, loginOptions{})
	for _, want := range []string{"Sync? [A/n/p]:", "Projects you add later with shmem init sync"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "old-job") {
		t.Errorf("the question listed a project that isn't on the list:\n%s", out)
	}
	if got := accountCounts(t); got["work"] != 1 || got["api"] != 2 || got["old-job"] != 0 {
		t.Errorf("account = %v; want work 1, api 2, no old-job", got)
	}
}

func TestScopedSync_QuestionPickKeepsTheRestLocal(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 1, "api": 2})
	scopedMachine(t, "work", "api")
	answerSync(t, "p\nwork\n")
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})
	if got := accountCounts(t); got["work"] != 1 || got["api"] != 0 {
		t.Errorf("account = %v; want work 1, no api", got)
	}
	if !projects.IsLocalOnly("api") {
		t.Error("the project left out isn't marked local-only")
	}
}

// A scoped machine whose list can't be read waits: the pull doesn't
// walk past the account's memory, so it is still there to take once
// the list is back.
func TestScopedSync_UnreadableListPausesThePull(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	defaultMachineUploads(t, iss, base, map[string]int{"old-job": 3, "work": 2})

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@agent", 0)
	scopedMachine(t)
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})

	if err := os.Remove(scope.ListPath()); err != nil {
		t.Fatal(err)
	}
	if n, err := pullSinceCursor("", loginPullTimeout, false, nil); err != nil || n != 0 {
		t.Fatalf("pull without a list: %d, %v; want nothing", n, err)
	}
	if err := scope.Add("work", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if n, err := pullSinceCursor("", loginPullTimeout, false, nil); err != nil || n != 2 {
		t.Fatalf("pull once the list is back: %d, %v; want work's 2", n, err)
	}
}

// Leaving scoped mode while signed in keeps what the list kept here on
// this machine, and brings down what the list kept out.
func TestScopedSync_LeavingScopedMode(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	defaultMachineUploads(t, iss, base, map[string]int{"elsewhere": 2})

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedProjects(t, "dana@desktop", map[string]int{"old-job": 3, "work": 1})
	scopedMachine(t, "work")
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})

	var err error
	out := captureStdout(t, func() { err = leaveScopedMode() })
	if err != nil {
		t.Fatal(err)
	}
	if scope.Load().Scoped {
		t.Fatal("still scoped")
	}
	if !strings.Contains(out, "old-job") || !projects.IsLocalOnly("old-job") || projects.IsLocalOnly("work") {
		t.Errorf("local-only = %v; want old-job only\n%s", projects.LocalOnlyProjects(), out)
	}
	if got := accountCounts(t); got["old-job"] != 0 || got["work"] != 1 {
		t.Errorf("account = %v; leaving scoped mode uploaded what the list kept here", got)
	}
	counts, cerr := localProjectCounts()
	if cerr != nil {
		t.Fatal(cerr)
	}
	if counts["elsewhere"] != 2 {
		t.Errorf("this machine = %v; want the account's elsewhere downloaded", counts)
	}
}

// A choice left pending before the machine was scoped is settled for
// every project it held: one that is off the list now is released, not
// left marked local-only.
func TestScopedSync_PendingChoiceFromBeforeScopedMode(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"old-job": 3, "work": 1})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})
	if !projects.IsLocalOnly("old-job") || !projects.IsLocalOnly("work") {
		t.Fatalf("held = %v; want both projects held for the choice", projects.LocalOnlyProjects())
	}

	scopedMachine(t, "work")
	loginHere(t, base, loginOptions{Sync: syncAll})
	if marks := projects.LocalOnlyProjects(); len(marks) != 0 {
		t.Errorf("local-only after the choice = %v; want none", marks)
	}
	if got := accountCounts(t); got["work"] != 1 || got["old-job"] != 0 {
		t.Errorf("account = %v; want work 1, no old-job", got)
	}
}
