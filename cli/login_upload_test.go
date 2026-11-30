package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// seedProjects adds memories this machine wrote before signing in, n
// to each named project ("" is the default project). It moves the test
// out of this repo, whose .shmem/project would otherwise name the
// default.
func seedProjects(t *testing.T, stamp string, perProject map[string]int) {
	t.Helper()
	t.Chdir(t.TempDir())
	seedMachine(t, stamp, 0)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for project, n := range perProject {
		for i := 0; i < n; i++ {
			if _, err := memDB.InsertFact(types.Fact{
				ID: types.NewFactID(), Content: project + " memory " + string(rune('a'+i)),
				Source: types.SourceUser, Timestamp: time.Now().Add(-time.Duration(i+1) * time.Hour),
				CallerUser: stamp, CallerAgent: "claude-code", Project: project,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// answerSync plays the person at login's question about which projects
// sync: a terminal to ask on, and what they type.
func answerSync(t *testing.T, typed string) {
	t.Helper()
	origIn, origTTY := loginInput, loginSyncInteractive
	loginInput = strings.NewReader(typed)
	loginSyncInteractive = func() bool { return true }
	t.Cleanup(func() { loginInput, loginSyncInteractive = origIn, origTTY })
}

// noTerminal makes login's question find nobody to ask.
func noTerminal(t *testing.T) {
	t.Helper()
	orig := loginSyncInteractive
	loginSyncInteractive = func() bool { return false }
	t.Cleanup(func() { loginSyncInteractive = orig })
}

// secondMachineDownloads signs a fresh machine in to the account and
// returns its output, which says what the account holds.
func secondMachineDownloads(t *testing.T, iss *oidctest.Issuer, base string) string {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@desktop", 0)
	approveWhenAsked(t, iss, "dana@example.com")
	return captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("second machine: %v", err)
		}
	})
}

func loginHere(t *testing.T, base string, o loginOptions) string {
	t.Helper()
	o.Server = base + "/mcp"
	return captureStdout(t, func() {
		if err := runLogin(context.Background(), o); err != nil {
			t.Errorf("login: %v", err)
		}
	})
}

// With nobody to ask (an agent or a script running login), none of the
// machine's projects sync: they're all kept local, now and later, and
// say so. A project started after login syncs.
func TestLogin_FirstSyncUnaskedSyncsNone(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 2, "old-job": 3})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := loginHere(t, base, loginOptions{})
	for _, want := range []string{
		"✓ signed in as dana@example.com",
		"This machine has 5 memories in 2 projects",
		"  - old-job: 3 memories\n  - default (memory saved outside a project): 2 memories",
		"Projects you start using later sync.",
		"None of them sync for now: there's no terminal to ask on.",
		"· kept on this machine only: old-job, default (5 memories). To sync one later: shmem admin project sync <name>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "✓ uploaded") {
		t.Errorf("login uploaded unasked:\n%s", out)
	}
	if !projects.IsLocalOnly("old-job") || !projects.IsLocalOnly("default") {
		t.Errorf("local-only after = %v; want old-job and default", projects.LocalOnlyProjects())
	}
	if out := secondMachineDownloads(t, iss, base); strings.Contains(out, "✓ downloaded") {
		t.Errorf("the account holds memory nobody chose to sync:\n%s", out)
	}
}

// A project kept local stays local for new memory too; one started
// after login syncs.
func TestLogin_KeptProjectStaysLocalForNewMemory(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"old-job": 1, "work": 1})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{SyncProjects: []string{"work"}})

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, closer := openHostedSyncFor(memDB, "")
	if synced == nil {
		t.Fatal("no hosted sync")
	}
	for _, p := range []string{"old-job", "work", "fresh"} {
		if _, err := synced.InsertFact(types.Fact{Content: "new in " + p, Source: types.SourceUser, CallerUser: "dana@laptop", Project: p}); err != nil {
			t.Fatal(err)
		}
	}
	closer()
	memDB.Close()

	var remote projectCounts
	if _, _, err := callRemoteToolStructured(context.Background(), "list_project_counts", nil, &remote); err != nil {
		t.Fatal(err)
	}
	if remote.Counts["old-job"] != 0 || remote.Counts["work"] != 2 || remote.Counts["fresh"] != 1 {
		t.Errorf("account = %v; want old-job kept here, work's 2 and fresh's 1 synced", remote.Counts)
	}
}

// Enter at the question, the default, syncs none.
func TestLogin_SyncQuestionDefaultsToNone(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 3})
	answerSync(t, "\n")
	approveWhenAsked(t, iss, "dana@example.com")

	out := loginHere(t, base, loginOptions{})
	if !strings.Contains(out, "Sync? [a/N/p]: ") || !strings.Contains(out, "· kept on this machine only: default (3 memories)") || strings.Contains(out, "✓ uploaded") {
		t.Errorf("output:\n%s", out)
	}
	if !projects.IsLocalOnly("default") {
		t.Error("default isn't local-only")
	}
}

// "a" syncs all of them.
func TestLogin_SyncQuestionAll(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 1, "work": 2})
	answerSync(t, "a\n")
	approveWhenAsked(t, iss, "dana@example.com")

	out := loginHere(t, base, loginOptions{})
	if !strings.Contains(out, "✓ uploaded 3 memories from this machine") || strings.Contains(out, "kept on this machine") {
		t.Errorf("output:\n%s", out)
	}
	if l := projects.LocalOnlyProjects(); len(l) != 0 {
		t.Errorf("local-only after syncing all = %v", l)
	}
	if out := secondMachineDownloads(t, iss, base); !strings.Contains(out, "✓ downloaded 3 memories") {
		t.Errorf("second machine:\n%s", out)
	}
}

// "p" picks the projects that sync, by number or name; the rest stay.
func TestLogin_SyncQuestionPicksProjects(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	// Listed largest first: 1. old-job, 2. work, 3. default.
	seedProjects(t, "dana@laptop", map[string]int{"": 1, "work": 2, "old-job": 3})
	answerSync(t, "p\n2, default, nope\n")
	approveWhenAsked(t, iss, "dana@example.com")

	out := loginHere(t, base, loginOptions{})
	for _, want := range []string{
		"    1. old-job",
		"    2. work",
		"    3. default (memory saved outside a project)",
		`no project "nope" here; skipping it`,
		"✓ uploaded 3 memories from this machine",
		"· kept on this machine only: old-job (3 memories)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if l := projects.LocalOnlyProjects(); len(l) != 1 || l[0] != "old-job" {
		t.Errorf("local-only = %v; want old-job", l)
	}
	if out := secondMachineDownloads(t, iss, base); !strings.Contains(out, "✓ downloaded 3 memories") {
		t.Errorf("second machine should get work's 2 and default's 1:\n%s", out)
	}
}

// --sync-project answers for scripts, with no terminal; a name with no
// memory here is skipped.
func TestLogin_SyncProjectFlag(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2, "old-job": 3})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := loginHere(t, base, loginOptions{SyncProjects: []string{"work", "wrok"}})
	if !strings.Contains(out, "✓ uploaded 2 memories from this machine") || !strings.Contains(out, "· kept on this machine only: old-job (3 memories)") ||
		strings.Contains(out, "no terminal") {
		t.Errorf("output:\n%s", out)
	}
}

// --sync none keeps them all.
func TestLogin_SyncNoneFlag(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 1})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	out := loginHere(t, base, loginOptions{Sync: syncNone})
	if !strings.Contains(out, "· kept on this machine only: work (1 memory)") || strings.Contains(out, "no terminal") {
		t.Errorf("output:\n%s", out)
	}
}

// Signing in again isn't a first sync: nothing is asked or changed.
func TestLogin_SignInAgainAsksNothing(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 2})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{Sync: syncAll})
	approveWhenAsked(t, iss, "dana@example.com")
	out := loginHere(t, base, loginOptions{again: true})
	if strings.Contains(out, "This machine has") || strings.Contains(out, "kept on this machine") || len(projects.LocalOnlyProjects()) != 0 {
		t.Errorf("signing in again asked which projects sync:\n%s", out)
	}
}

func TestCheckSyncFlags(t *testing.T) {
	for _, tc := range []struct {
		o  loginOptions
		ok bool
	}{
		{loginOptions{}, true},
		{loginOptions{Sync: syncAsk}, true},
		{loginOptions{Sync: syncAll}, true},
		{loginOptions{Sync: syncNone}, true},
		{loginOptions{Sync: syncAsk, SyncProjects: []string{"x"}}, true},
		{loginOptions{Sync: "some"}, false},
		{loginOptions{Sync: syncAll, SyncProjects: []string{"x"}}, false},
		{loginOptions{Sync: syncNone, SyncProjects: []string{"x"}}, false},
	} {
		if err := checkSyncFlags(tc.o); (err == nil) != tc.ok {
			t.Errorf("checkSyncFlags(%+v) = %v", tc.o, err)
		}
	}
}

// Signing in as another account and syncing none sends nothing to it,
// not even writes that were waiting in the push queue for the old
// account.
func TestLogin_SwitchAccountNoneHoldsTheQueue(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 2})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{Sync: syncAll})
	q, err := pending.Open(filepath.Join(projects.GetShmemRoot(), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Append(types.Fact{Content: "queued for dana", Source: types.SourceUser, Timestamp: time.Now(), DedupKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	q.Close()

	approveWhenAsked(t, iss, "erin@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{SwitchAccount: true}); err != nil {
			t.Errorf("switch: %v", err)
		}
	})
	if strings.Contains(out, "✓ uploaded") {
		t.Errorf("the switch uploaded unasked:\n%s", out)
	}
	if n := unsentCount(); n != 0 {
		t.Errorf("queue after the switch holds %d", n)
	}

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "erin@desktop", 0)
	approveWhenAsked(t, iss, "erin@example.com")
	out = loginHere(t, base, loginOptions{})
	if strings.Contains(out, "✓ downloaded") {
		t.Errorf("the new account holds memory nobody chose to sync:\n%s", out)
	}
}

// Signing back in to the account this machine synced as before signing
// out doesn't ask again: that choice stands.
func TestLogin_SignBackInAfterLogoutAsksNothing(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 1, "old-job": 1})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{SyncProjects: []string{"work"}})
	captureStdout(t, func() {
		if err := runLogout(context.Background()); err != nil {
			t.Error(err)
		}
	})
	approveWhenAsked(t, iss, "dana@example.com")
	out := loginHere(t, base, loginOptions{})
	if strings.Contains(out, "This machine has") || strings.Contains(out, "None of them sync") {
		t.Errorf("signing back in asked again:\n%s", out)
	}
	if l := projects.LocalOnlyProjects(); len(l) != 1 || l[0] != "old-job" {
		t.Errorf("local-only after signing back in = %v; want old-job still", l)
	}
}

// Share events a project's upload sends along aren't memories: the
// counts are memories only.
func TestLogin_SyncProjectCountsMemoriesOnly(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2, "old-job": 3})
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []string{"share", "unshare"} {
		f := types.Fact{ID: types.NewFactID(), Content: "[share-event] " + ev, Source: types.SourceTool,
			Timestamp: time.Now(), CallerUser: "dana@laptop", Project: "work",
			Metadata: map[string]string{"kind": "share-event", "event": ev, "project": "work", "fact_ids": "f1"}}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", SyncProjects: []string{"work"}}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ uploaded 2 memories from this machine") || !strings.Contains(out, "· kept on this machine only: old-job (3 memories)") {
		t.Errorf("output:\n%s", out)
	}
}

// A choice nobody made (no terminal to ask on) is reported, and running
// login again on the signed-in machine makes it.
func TestLogin_PendingChoiceMadeLater(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2, "old-job": 1})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	loginHere(t, base, loginOptions{})
	if n := loginflow.PendingChoiceNotice("shmem login"); !strings.Contains(n, "None of this machine's projects sync") {
		t.Fatalf("pending notice = %q", n)
	}
	var status strings.Builder
	printAccountLines(&status, account.Load(), time.Now())
	if !strings.Contains(status.String(), "no one has chosen which should") {
		t.Errorf("status:\n%s", status.String())
	}

	out := loginHere(t, base, loginOptions{SyncProjects: []string{"work"}})
	for _, want := range []string{"Already signed in", "✓ uploaded 2 memories from this machine", "· kept on this machine only: old-job (1 memory)"} {
		if !strings.Contains(out, want) {
			t.Errorf("second login lacks %q:\n%s", want, out)
		}
	}
	if _, pending := loginflow.PendingChoice(); pending {
		t.Error("still pending after the choice")
	}
}
