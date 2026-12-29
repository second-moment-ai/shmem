package mcpserver

import (
	"errors"
	"github.com/second-moment-ai/shmem/internal/db"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// retractWorld is dan's server root with one fact placed in a granted
// project ("team"), a second granted project ("other"), and an
// ungranted one ("notes").
type retractWorld struct {
	owner RequestScope
	fact  types.FactID
}

func newRetractWorld(t *testing.T, projects ...string) retractWorld {
	t.Helper()
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_CALLER_USER", "")
	root := t.TempDir()
	w := retractWorld{owner: RequestScope{Root: root, User: "dan", Owner: "dan"}}
	for _, p := range []string{"team", "other"} {
		if err := os.MkdirAll(filepath.Join(root, "projects", p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := permissions.SaveProjectPermissions(filepath.Join(root, "projects", p), &permissions.ProjectPermissions{
			Owner: "dan", Grants: []permissions.Grant{{Group: "dan/" + p, Perms: permissions.PermRW}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	w.fact = addTestFact(t, w.owner, "the burst clamp used Refill instead of Burst", "dan")
	for _, p := range projects {
		if _, err := AddMembershipSrv(newTestLLM(), w.owner, string(w.fact), p, nil); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// unshareEvents lists the unshare events in a project of the root, as
// a subscriber's sweep would read them.
func (w retractWorld) unshareEvents(t *testing.T, project string) []types.Fact {
	t.Helper()
	l := newTestLLM()
	rows, err := ListMembershipsSinceSrv(l, RequestScope{Root: w.owner.Root, User: "dan", Owner: "dan", Project: project}, time.Unix(0, 0).Format(time.RFC3339Nano), 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range rows.Memberships {
		ids = append(ids, string(m.FactID))
	}
	if len(ids) == 0 {
		return nil
	}
	got, err := GetFactsSrv(l, w.owner, ids)
	if err != nil {
		t.Fatal(err)
	}
	var out []types.Fact
	for _, f := range got.Facts {
		if f.Metadata["kind"] == "share-event" && f.Metadata["event"] == "unshare" {
			out = append(out, f)
		}
	}
	return out
}

func (w retractWorld) assertRetracted(t *testing.T, project string, want bool) {
	t.Helper()
	evs := w.unshareEvents(t, project)
	if !want {
		if len(evs) != 0 {
			t.Errorf("%s: got %d unshare event(s), want none", project, len(evs))
		}
		return
	}
	if len(evs) != 1 || evs[0].Metadata["fact_ids"] != string(w.fact) {
		t.Fatalf("%s: unshare events = %+v, want one naming %s", project, evs, w.fact)
	}
}

func TestDeleteMemory_OwnerRetractsFromEverySharedProject(t *testing.T) {
	w := newRetractWorld(t, "team", "other", "notes")

	result, err := DeleteMemory(newTestLLM(), w.owner, []string{string(w.fact)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "Deleted 1 of 1") || !strings.Contains(result, "Retracted 1 fact(s) from team") {
		t.Errorf("result = %q", result)
	}
	w.assertRetracted(t, "team", true)
	w.assertRetracted(t, "other", true)
	w.assertRetracted(t, "notes", false) // no grants: nobody to tell

	ev := w.unshareEvents(t, "team")[0]
	if ev.CallerUser != "dan" || ev.Metadata["actor"] != "dan" || ev.Metadata[store.ViaKey] != "" {
		t.Errorf("owner's event attribution = %+v", ev)
	}
	got, _ := GetFactsSrv(newTestLLM(), w.owner, []string{string(w.fact)})
	if len(got.Facts) != 0 {
		t.Error("the fact survived its owner's delete")
	}
}

// A client that already retracted (an unshare moves the membership out
// of the project, writing its own event) gets no second event there.
func TestDeleteMemory_NoSecondEventAfterClientRetraction(t *testing.T) {
	w := newRetractWorld(t, "team")
	if _, err := RemoveMembershipSrv(newTestLLM(), w.owner, string(w.fact), "team"); err != nil {
		t.Fatal(err)
	}
	if _, err := DeleteMemory(newTestLLM(), w.owner, []string{string(w.fact)}); err != nil {
		t.Fatal(err)
	}
	w.assertRetracted(t, "team", false)
}

func TestDeleteMemory_CrossUserRetractsOnlyFromGrantedProject(t *testing.T) {
	w := newRetractWorld(t, "team", "other")
	grantee := RequestScope{Root: w.owner.Root, User: "taylor", Owner: "dan", CrossUser: true, Project: "team"}

	result, err := DeleteMemory(newTestLLM(), grantee, []string{string(w.fact)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "Retracted 1 fact(s) from dan/team") {
		t.Errorf("result = %q", result)
	}
	w.assertRetracted(t, "team", true)
	w.assertRetracted(t, "other", false) // beyond taylor's grant

	ev := w.unshareEvents(t, "team")[0]
	if ev.CallerUser != "taylor" || ev.OwnerUser != "taylor" || ev.Metadata[store.ViaKey] != store.ViaWire {
		t.Errorf("grantee's event attribution = %+v", ev)
	}
	got, _ := GetFactsSrv(newTestLLM(), w.owner, []string{string(w.fact)})
	if len(got.Facts) != 1 {
		t.Error("a cross-user delete removed the owner's bytes")
	}
}

// A cross-user delete naming a fact outside the grant fails before any
// retraction is published.
// A grantee's delete reaches only the granted project: an id outside it
// is left alone, as an id that doesn't exist is, and the rest proceeds.
func TestDeleteMemory_CrossUserOutsideIDsAreNoOps(t *testing.T) {
	w := newRetractWorld(t, "team")
	outside := addTestFact(t, w.owner, "dan's private note", "dan")
	grantee := RequestScope{Root: w.owner.Root, User: "taylor", Owner: "dan", CrossUser: true, Project: "team"}

	if _, err := DeleteMemory(newTestLLM(), grantee, []string{string(w.fact), string(outside)}); err != nil {
		t.Fatalf("delete within the grant: %v", err)
	}
	w.assertRetracted(t, "team", true)
	if got, err := GetFactsSrv(newTestLLM(), w.owner, []string{string(outside)}); err != nil || len(got.Facts) != 1 {
		t.Fatalf("the fact outside the grant was touched: %+v, %v", got, err)
	}
	// A retry of the same delete succeeds.
	if _, err := DeleteMemory(newTestLLM(), grantee, []string{string(w.fact)}); err != nil {
		t.Fatalf("retried delete: %v", err)
	}
}

func TestDeleteProject_RetractsFromOtherSharedProjects(t *testing.T) {
	w := newRetractWorld(t, "doomed", "team", "notes")

	result, err := deleteProjectSrv(w.owner, "doomed")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "1 facts removed") || !strings.Contains(result, "from team") {
		t.Errorf("result = %q", result)
	}
	w.assertRetracted(t, "team", true)
	w.assertRetracted(t, "notes", false)
	w.assertRetracted(t, "doomed", false) // its grants go with it; subscribers drop the space

	if _, err := deleteProjectSrv(w.owner, "../elsewhere"); err == nil {
		t.Error("a path-like project name should be refused")
	}
}

func TestRetraction_BatchesLargeDeletes(t *testing.T) {
	w := newRetractWorld(t, "team")
	ids := []string{string(w.fact)}
	for i := 0; i < retractionBatch; i++ {
		id := addTestFact(t, w.owner, "bulk fact "+string(rune('a'+i%26)), "dan")
		if _, err := AddMembershipSrv(newTestLLM(), w.owner, string(id), "team", nil); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(id))
	}
	if _, err := DeleteMemory(newTestLLM(), w.owner, ids); err != nil {
		t.Fatal(err)
	}
	evs := w.unshareEvents(t, "team")
	if len(evs) != 2 {
		t.Fatalf("got %d events for %d ids, want 2", len(evs), len(ids))
	}
	var named []string
	for _, ev := range evs {
		named = append(named, strings.Split(ev.Metadata["fact_ids"], ",")...)
	}
	slices.Sort(named)
	slices.Sort(ids)
	if !slices.Equal(named, ids) {
		t.Errorf("events name %d ids, want all %d", len(named), len(ids))
	}
}

// A delete that fails part-way retracts only the facts it removed: a
// fact left in place must not vanish from its readers. Covers both
// delete_memory and delete_project.
func TestDelete_PartialFailureRetractsOnlyRemovedFacts(t *testing.T) {
	for _, tc := range []struct {
		name string
		del  func(w retractWorld, ids []string) error
	}{
		{"delete_memory", func(w retractWorld, ids []string) error {
			_, err := DeleteMemory(newTestLLM(), w.owner, ids)
			return err
		}},
		{"delete_project", func(w retractWorld, _ []string) error {
			_, err := deleteProjectSrv(w.owner, "doomed")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRetractWorld(t, "doomed", "team")
			second := addTestFact(t, w.owner, "a second shared fact", "dan")
			for _, p := range []string{"doomed", "team"} {
				if _, err := AddMembershipSrv(newTestLLM(), w.owner, string(second), p, nil); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			orig := deleteFact
			t.Cleanup(func() { deleteFact = orig })
			deleteFact = func(memDB *db.MemoryDB, id types.FactID) (bool, error) {
				if calls++; calls > 1 {
					return false, errors.New("injected store failure")
				}
				return orig(memDB, id)
			}

			if err := tc.del(w, []string{string(w.fact), string(second)}); err == nil {
				t.Fatal("want the injected failure")
			}
			evs := w.unshareEvents(t, "team")
			if len(evs) != 1 || strings.Contains(evs[0].Metadata["fact_ids"], ",") {
				t.Fatalf("unshare events = %+v, want one naming only the removed fact", evs)
			}
			kept := types.FactID(string(second))
			if evs[0].Metadata["fact_ids"] == string(second) {
				kept = w.fact
			}
			got, _ := GetFactsSrv(newTestLLM(), w.owner, []string{string(kept)})
			if len(got.Facts) != 1 {
				t.Errorf("the fact the failure left in place is gone")
			}
			if named := w.deleted(t); !slices.Equal(named, []string{evs[0].Metadata["fact_ids"]}) {
				t.Errorf("delete events name %v, want only the removed fact", named)
			}
		})
	}
}

// deleted lists the ids the root's delete events name, as the owner's
// other machines read them from the own-root stream.
func (w retractWorld) deleted(t *testing.T) []string {
	t.Helper()
	out, err := ListFactsSince(newTestLLM(), w.owner, time.Unix(0, 0).Format(time.RFC3339Nano), nil, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range out.Facts {
		if sync.IsDeleteEvent(f) {
			ids = append(ids, strings.Split(f.Metadata["fact_ids"], ",")...)
		}
	}
	slices.Sort(ids)
	return ids
}

// An owner's delete of an unshared fact still reaches their other
// machines: the root records it as an id-only delete event, naming
// only what the delete removed.
func TestDeleteMemory_WritesOwnDeleteEvent(t *testing.T) {
	w := newRetractWorld(t)
	never := types.NewFactID()

	if _, err := DeleteMemory(newTestLLM(), w.owner, []string{string(w.fact), string(never), string(w.fact)}); err != nil {
		t.Fatal(err)
	}
	if got := w.deleted(t); !slices.Equal(got, []string{string(w.fact)}) {
		t.Fatalf("delete events name %v, want only %s", got, w.fact)
	}
	out, _ := ListFactsSince(newTestLLM(), w.owner, time.Unix(0, 0).Format(time.RFC3339Nano), nil, 5000)
	for _, f := range out.Facts {
		if !sync.IsDeleteEvent(f) {
			continue
		}
		if f.CallerUser != "dan" || f.OwnerUser != "dan" || f.Metadata[store.ViaKey] != "" {
			t.Errorf("delete event attribution = %+v", f)
		}
		if strings.Contains(f.Content, "burst clamp") {
			t.Errorf("delete event carries content: %q", f.Content)
		}
	}
}

// A grantee's delete is an unshare from one project, not a delete from
// the owner's root: it writes no delete event.
func TestDeleteMemory_CrossUserWritesNoDeleteEvent(t *testing.T) {
	w := newRetractWorld(t, "team")
	grantee := RequestScope{Root: w.owner.Root, User: "taylor", Owner: "dan", CrossUser: true, Project: "team"}
	if _, err := DeleteMemory(newTestLLM(), grantee, []string{string(w.fact)}); err != nil {
		t.Fatal(err)
	}
	if got := w.deleted(t); len(got) != 0 {
		t.Errorf("cross-user delete wrote delete events naming %v", got)
	}
}

func TestDeleteProject_WritesOwnDeleteEvents(t *testing.T) {
	w := newRetractWorld(t, "doomed")
	if _, err := deleteProjectSrv(w.owner, "doomed"); err != nil {
		t.Fatal(err)
	}
	if got := w.deleted(t); !slices.Equal(got, []string{string(w.fact)}) {
		t.Errorf("delete events name %v, want %s", got, w.fact)
	}
}
