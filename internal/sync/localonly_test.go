package sync

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/types"
)

func unsyncEvent(actor, project string, ids ...types.FactID) types.Fact {
	ev := deleteEvent(actor, ids...)
	ev.Metadata["event"] = UnsyncEvent
	ev.Metadata[UnsyncedProjectKey] = project
	return ev
}

// addInProjects adds a local fact placed in each of projects.
func addInProjects(t *testing.T, memDB *db.MemoryDB, content string, in ...string) types.FactID {
	t.Helper()
	id := addLocal(t, memDB, content, nil)
	for _, p := range in {
		if _, err := memDB.Store.AddMembership(id, p, "alice", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func markLocalOnly(t *testing.T, project string) {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := projects.SetLocalOnly(project, true); err != nil {
		t.Fatal(err)
	}
}

// A delete from the account leaves a fact alone only when every project
// it's in here is local-only: one also in a project that syncs is still
// the account's there.
func TestApplyDeleteEvents_LocalOnly(t *testing.T) {
	local, q := newDeleteWorld(t)
	markLocalOnly(t, "old-job")
	onlyLocal := addInProjects(t, local, "only in old-job", "old-job")
	alsoSynced := addInProjects(t, local, "in old-job and work", "old-job", "work")
	synced := addInProjects(t, local, "only in work", "work")

	n, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", onlyLocal, alsoSynced, synced)})
	if err != nil || n != 2 {
		t.Fatalf("deleted %d, %v; want 2", n, err)
	}
	if !present(local, onlyLocal) || present(local, alsoSynced) || present(local, synced) {
		t.Errorf("present: only-local=%v also-synced=%v synced=%v; want true false false",
			present(local, onlyLocal), present(local, alsoSynced), present(local, synced))
	}
}

// The default project counts as local-only for a fact in no project.
func TestApplyDeleteEvents_LocalOnlyDefault(t *testing.T) {
	local, q := newDeleteWorld(t)
	markLocalOnly(t, "default")
	id := addLocal(t, local, "in no project", nil)
	if _, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", id)}); err != nil {
		t.Fatal(err)
	}
	if !present(local, id) {
		t.Error("a fact in local-only default was deleted")
	}
}

// A fact that arrives after the delete event naming it, in the same
// page, was put back on the account since: it stays.
func TestApplyDeleteEvents_ReuploadedInSamePage(t *testing.T) {
	local, q := newDeleteWorld(t)
	id := addLocal(t, local, "re-uploaded", nil)
	f, _ := local.Store.Get(id)
	n, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", id), *f})
	if err != nil || n != 0 || !present(local, id) {
		t.Errorf("deleted %d (%v), present=%v; want the re-upload kept", n, err, present(local, id))
	}
	// Before the event, it is the copy the delete removed.
	n, err = ApplyDeleteEvents(local, q, "alice", []types.Fact{*f, deleteEvent("alice", id)})
	if err != nil || n != 1 || present(local, id) {
		t.Errorf("deleted %d (%v), present=%v; want it deleted", n, err, present(local, id))
	}
}

// An unsync event takes the facts out of the project here, unless the
// project is local-only here; the facts themselves stay.
func TestApplyDeleteEvents_UnsyncEvent(t *testing.T) {
	local, q := newDeleteWorld(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	id := addInProjects(t, local, "in old-job and work", "old-job", "work")
	if _, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{unsyncEvent("alice", "old-job", id)}); err != nil {
		t.Fatal(err)
	}
	ms, _ := local.Store.MembershipsOf(id)
	if !present(local, id) || len(ms) != 1 || ms[0].Project != "work" {
		t.Errorf("memberships after = %v, present=%v; want work only", ms, present(local, id))
	}

	// On the machine that unsynced, nothing changes.
	other := addInProjects(t, local, "another", "mine", "work")
	if err := projects.SetLocalOnly("mine", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{unsyncEvent("alice", "mine", other)}); err != nil {
		t.Fatal(err)
	}
	if ms, _ := local.Store.MembershipsOf(other); len(ms) != 2 {
		t.Errorf("a local-only project's unsync event changed memberships: %v", ms)
	}

	// Another account's event is ignored.
	third := addInProjects(t, local, "third", "x", "work")
	if _, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{unsyncEvent("mallory", "x", third)}); err != nil {
		t.Fatal(err)
	}
	if ms, _ := local.Store.MembershipsOf(third); len(ms) != 2 {
		t.Errorf("an untrusted unsync event changed memberships: %v", ms)
	}
}

// An unsync event that can't be applied is an error, so the page is
// pulled again.
func TestApplyDeleteEvents_UnsyncEventError(t *testing.T) {
	local, q := newDeleteWorld(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	id := addInProjects(t, local, "x", "old-job", "work")
	local.Close()
	_, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{unsyncEvent("alice", "old-job", id)})
	if err == nil || !strings.Contains(err.Error(), "unsynced on another machine") {
		t.Errorf("err = %v", err)
	}
}

// A project that is only off a scoped machine's list is not local-only
// for deletes: its copies here came from the account, and a delete made
// on another machine still reaches them.
func TestApplyDeleteEvents_UnlistedProjectOnAScopedMachine(t *testing.T) {
	local, q := newDeleteWorld(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scope.Add("api", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	unlisted := addInProjects(t, local, "pulled before the machine was scoped", "web")
	n, err := ApplyDeleteEvents(local, q, "alice", []types.Fact{deleteEvent("alice", unlisted)})
	if err != nil || n != 1 || present(local, unlisted) {
		t.Fatalf("deleted %d (%v), present=%v; want the copy in an unlisted project deleted", n, err, present(local, unlisted))
	}
}
