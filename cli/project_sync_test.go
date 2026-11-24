package cli

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// machine is one of a test account's machines: its own root, store and
// author stamp. use switches the test to it.
type machine struct{ root, tree, stamp string }

func newMachine(t *testing.T, stamp string) machine {
	t.Helper()
	return machine{root: t.TempDir(), tree: t.TempDir(), stamp: stamp}
}

func (m machine) use(t *testing.T) {
	t.Helper()
	t.Setenv("SHMEM_ROOT", m.root)
	t.Setenv("SHMEM_TREE_PATH", m.tree)
	t.Setenv("SHMEM_CALLER_USER", m.stamp)
}

// projectCountsHere is this machine's memories by project.
func projectCountsHere(t *testing.T) map[string]int {
	t.Helper()
	c, err := localProjectCounts()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pullHere(t *testing.T) {
	t.Helper()
	captureStdout(t, func() {
		if _, err := pullSinceCursor("origin", time.Minute, false, nil); err != nil {
			t.Errorf("pull: %v", err)
		}
	})
}

// Unsyncing a project makes its memory local to the machine that asked:
// the account and the other machines drop what was only in it, a
// memory also in another project just leaves it, and the asking machine
// keeps everything, writes new memory in it without syncing, and can
// sync it again.
func TestProjectUnsync_EndToEnd(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	noTerminal(t)
	laptop, desktop := newMachine(t, "dana@laptop"), newMachine(t, "dana@desktop")

	// The laptop: 2 in work, 3 in old-job, one of those also in work.
	laptop.use(t)
	seedProjects(t, laptop.stamp, map[string]int{"work": 2, "old-job": 3})
	t.Setenv("SHMEM_TREE_PATH", projects.GetActiveDBPath()) // seedProjects picked the store
	laptop.tree = projects.GetActiveDBPath()
	memDB, err := db.Open(laptop.tree, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	inOldJob, err := memDB.Store.FactIDsInProjects([]string{"old-job"})
	if err != nil {
		t.Fatal(err)
	}
	var both types.FactID
	for id := range inOldJob {
		both = id
		break
	}
	if _, err := memDB.Store.AddMembership(both, "work", laptop.stamp, time.Now()); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	approveWhenAsked(t, iss, "dana@example.com")
	captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
			t.Fatal(err)
		}
	})
	// A full upload sends each fact under its primary project only;
	// place the shared one in work on the account too.
	if _, err := callRemoteTool(context.Background(), "add_membership", map[string]any{"fact_id": string(both), "project": "work"}); err != nil {
		t.Fatal(err)
	}

	// The desktop catches up on all of it.
	desktop.use(t)
	approveWhenAsked(t, iss, "dana@example.com")
	captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Fatal(err)
		}
	})
	if c := projectCountsHere(t); c["old-job"] != 3 || c["work"] != 3 {
		t.Fatalf("desktop before = %v", c)
	}

	// The laptop sees both projects on the account, then unsyncs one.
	laptop.use(t)
	var list bytes.Buffer
	if ok, err := printSyncedProjects(context.Background(), &list); !ok || err != nil {
		t.Fatalf("list: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(list.String(), "old-job") || strings.Contains(list.String(), "local-only") {
		t.Errorf("list before:\n%s", list.String())
	}
	out := captureStdout(t, func() {
		if err := runProjectUnsync(context.Background(), "old-job", true); err != nil {
			t.Errorf("unsync: %v", err)
		}
	})
	for _, want := range []string{
		"3 memories on this machine stay here, local-only",
		"2 memories on your account are deleted there and from your other machines",
		`1 memory stay on your account in other projects; they leave "old-job" there`,
		`Unsynced "old-job": 2 memories deleted from your account, 1 memory still there in other projects.`,
		"To sync it again: shmem admin project sync old-job",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("unsync output lacks %q:\n%s", want, out)
		}
	}
	if !projects.IsLocalOnly("old-job") {
		t.Error("old-job isn't local-only after unsync")
	}

	// Pulling the events back changes nothing here.
	pullHere(t)
	if c := projectCountsHere(t); c["old-job"] != 3 || c["work"] != 3 {
		t.Errorf("laptop after its own unsync = %v, want everything kept", c)
	}

	// The desktop drops what was only in old-job; the one also in work
	// stays there.
	desktop.use(t)
	pullHere(t)
	if c := projectCountsHere(t); c["old-job"] != 0 || c["work"] != 3 {
		t.Errorf("desktop after the unsync = %v, want old-job gone and work's 3 kept", c)
	}

	// New memory in old-job on the laptop stays there.
	laptop.use(t)
	memDB, err = db.Open(laptop.tree, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, closer := openHostedSyncFor(memDB, "")
	if synced == nil {
		t.Fatal("no hosted sync")
	}
	if _, err := synced.InsertFact(types.Fact{Content: "new old-job memory", Source: types.SourceUser, CallerUser: laptop.stamp, Project: "old-job"}); err != nil {
		t.Fatal(err)
	}
	closer()
	memDB.Close()
	if n := unsentCount(); n != 0 {
		t.Errorf("a write in a local-only project queued %d upload(s)", n)
	}
	list.Reset()
	if _, err := printSyncedProjects(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(list.String(), "local-only: stays on this machine") {
		t.Errorf("list after:\n%s", list.String())
	}
	// A full push leaves it out too.
	out = captureStdout(t, func() {
		if err := runPushAll("", 100, 1, nil); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "Local-only:  4 facts in old-job left out") {
		t.Errorf("push --all:\n%s", out)
	}
	desktop.use(t)
	pullHere(t)
	if c := projectCountsHere(t); c["old-job"] != 0 {
		t.Errorf("desktop got local-only memory: %v", c)
	}

	// Syncing it again uploads all four, and the desktop gets them.
	laptop.use(t)
	captureStdout(t, func() {
		if err := runProjectSync(context.Background(), "old-job"); err != nil {
			t.Errorf("sync: %v", err)
		}
	})
	if projects.IsLocalOnly("old-job") {
		t.Error("old-job is still local-only after sync")
	}
	desktop.use(t)
	pullHere(t)
	// All four: the two only in old-job, the new one, and the one also
	// in work, which unsync kept there and sync puts back.
	if c := projectCountsHere(t); c["old-job"] != 4 || c["work"] != 3 {
		t.Errorf("desktop after sync = %v, want old-job's 4 back and work's 3", c)
	}
}

// Without a terminal, unsync asks for --yes and changes nothing.
func TestProjectUnsync_NeedsConfirmation(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	noTerminal(t)
	seedProjects(t, "dana@laptop", map[string]int{"old-job": 2})
	approveWhenAsked(t, iss, "dana@example.com")
	captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
			t.Fatal(err)
		}
	})
	orig := unsyncInteractive
	unsyncInteractive = func() bool { return false }
	t.Cleanup(func() { unsyncInteractive = orig })
	var err error
	captureStdout(t, func() { err = runProjectUnsync(context.Background(), "old-job", false) })
	if err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("err = %v", err)
	}
	if projects.IsLocalOnly("old-job") {
		t.Error("an unconfirmed unsync marked the project local-only")
	}

	// A wrong name at the prompt cancels.
	unsyncInteractive = func() bool { return true }
	unsyncIn = strings.NewReader("old-jbo\n")
	t.Cleanup(func() { unsyncIn = os.Stdin })
	out := captureStdout(t, func() {
		if err := runProjectUnsync(context.Background(), "old-job", false); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "Cancelled. Nothing changed.") || projects.IsLocalOnly("old-job") {
		t.Errorf("output:\n%s", out)
	}
}

// Signed out, there is nothing to unsync.
func TestProjectUnsync_NotSignedIn(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := runProjectUnsync(context.Background(), "x", true); err == nil || !strings.Contains(err.Error(), "isn't signed in") {
		t.Errorf("err = %v", err)
	}
}

// A shared project is unshared first, once the person confirms, and the
// confirmation says so.
func TestProjectUnsync_UnsharesFirst(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	noTerminal(t)
	seedProjects(t, "dana@laptop", map[string]int{"team-notes": 2})
	approveWhenAsked(t, iss, "dana@example.com")
	captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
			t.Fatal(err)
		}
	})
	ctx := context.Background()
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"create_project", map[string]any{"name": "team-notes"}},
		{"create_group", map[string]any{"name": "team"}},
		{"share_project", map[string]any{"project": "team-notes", "group": "dana@example.com/team", "permission": "r"}},
	} {
		if _, err := callRemoteTool(ctx, call.tool, call.args); err != nil {
			t.Fatalf("%s: %v", call.tool, err)
		}
	}

	orig := unsyncInteractive
	unsyncInteractive = func() bool { return true }
	unsyncIn = strings.NewReader("team-notes\n")
	t.Cleanup(func() { unsyncInteractive, unsyncIn = orig, os.Stdin })
	out := captureStdout(t, func() {
		if err := runProjectUnsync(ctx, "team-notes", false); err != nil {
			t.Errorf("unsync: %v", err)
		}
	})
	for _, want := range []string{
		`"team-notes" is shared with dana@example.com/team. Unsyncing unshares it first: they lose access to it.`,
		`Unshared "team-notes".`,
		`Unsynced "team-notes": 2 memories deleted from your account.`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if c := projectCountsHere(t); c["team-notes"] != 2 {
		t.Errorf("this machine lost its copies: %v", c)
	}
}

// Syncing a project straight after unsyncing it, before this machine
// pulled the unsync's events, keeps every copy here and puts the
// memory back on the account. It uses the default project: a named
// project's membership pull would fetch back copies a stray delete
// removed, and hide the bug.
func TestProjectSync_RightAfterUnsync(t *testing.T) {
	t.Chdir(t.TempDir()) // this repo's .shmem/project would name the default
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	noTerminal(t)
	seedProjects(t, "dana@laptop", map[string]int{"": 3})
	approveWhenAsked(t, iss, "dana@example.com")
	captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
			t.Fatal(err)
		}
	})
	ctx := context.Background()
	captureStdout(t, func() {
		if err := runProjectUnsync(ctx, "default", true); err != nil {
			t.Fatal(err)
		}
		if err := runProjectSync(ctx, "default"); err != nil {
			t.Fatal(err)
		}
	})
	pullHere(t)
	if c := projectCountsHere(t); c["default"] != 3 {
		t.Errorf("this machine after unsync, sync and a pull = %v; want default's 3", c)
	}
	var remote projectCounts
	if _, _, err := callRemoteToolStructured(ctx, "list_project_counts", nil, &remote); err != nil || remote.Counts["default"] != 3 {
		t.Errorf("account = %v (%v); want default's 3 back", remote.Counts, err)
	}
}

// Placing an existing memory into a local-only project keeps it on this
// machine: the account doesn't get the project back.
func TestProjectUnsync_PlacingStaysLocal(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	noTerminal(t)
	seedProjects(t, "dana@laptop", map[string]int{"old-job": 1, "work": 1})
	approveWhenAsked(t, iss, "dana@example.com")
	captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
			t.Fatal(err)
		}
	})
	ctx := context.Background()
	captureStdout(t, func() {
		if err := runProjectUnsync(ctx, "old-job", true); err != nil {
			t.Fatal(err)
		}
	})
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	inWork, _ := memDB.Store.FactIDsInProjects([]string{"work"})
	memDB.Close()
	var id string
	for k := range inWork {
		id = string(k)
	}
	if _, err := sharing.NewPublisher().Share([]string{id}, "old-job"); err != nil {
		t.Fatalf("placing into old-job: %v", err)
	}
	if c := projectCountsHere(t); c["old-job"] != 2 {
		t.Errorf("here = %v; want the placed memory in old-job", c)
	}
	var remote projectCounts
	if _, _, err := callRemoteToolStructured(ctx, "list_project_counts", nil, &remote); err != nil || remote.Counts["old-job"] != 0 {
		t.Errorf("account = %v (%v); want nothing in old-job", remote.Counts, err)
	}
}
