package mcpserver

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// rootEvents returns the own-root events of a kind in the root.
func rootEvents(t *testing.T, scope RequestScope, is func(types.Fact) bool) []types.Fact {
	t.Helper()
	memDB, _, release, err := cachedDB(llm.NewMockLLM(), scope)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var out []types.Fact
	for _, f := range all {
		if is(f) {
			out = append(out, f)
		}
	}
	return out
}

func TestUnsyncProject_DeletesOrUnplaces(t *testing.T) {
	isolateProjectEnv(t)
	w := newRetractWorld(t)
	only := addTestFact(t, w.owner, "only in notes", "dan")
	both := addTestFact(t, w.owner, "in notes and work", "dan")
	for _, m := range []struct {
		id      types.FactID
		project string
	}{{only, "notes"}, {both, "notes"}, {both, "work"}} {
		if _, err := AddMembershipSrv(newTestLLM(), w.owner, string(m.id), m.project, nil); err != nil {
			t.Fatal(err)
		}
	}

	dry, err := unsyncProjectSrv(w.owner, "notes", true)
	if err != nil || dry.Deleted != 1 || dry.Kept != 1 || len(dry.SharedWith) != 0 {
		t.Fatalf("dry run = %+v, %v", dry, err)
	}
	if c, _ := projectCountsSrv(w.owner); c.Counts["notes"] != 2 {
		t.Fatalf("a dry run changed the root: %v", c.Counts)
	}

	res, err := unsyncProjectSrv(w.owner, "notes", false)
	if err != nil || res.Deleted != 1 || res.Kept != 1 {
		t.Fatalf("unsync = %+v, %v", res, err)
	}
	c, err := projectCountsSrv(w.owner)
	if err != nil {
		t.Fatal(err)
	}
	if c.Counts["notes"] != 0 || c.Counts["work"] != 1 {
		t.Errorf("counts after = %v", c.Counts)
	}

	deletes := rootEvents(t, w.owner, sync.IsDeleteEvent)
	if len(deletes) != 1 || deletes[0].Metadata["fact_ids"] != string(only) {
		t.Errorf("delete events = %v", deletes)
	}
	unsyncs := rootEvents(t, w.owner, sync.IsUnsyncEvent)
	if len(unsyncs) != 1 || unsyncs[0].Metadata["fact_ids"] != string(both) || unsyncs[0].Metadata[sync.UnsyncedProjectKey] != "notes" || unsyncs[0].Project != "" {
		t.Errorf("unsync events = %v", unsyncs)
	}
	// The events don't keep the project alive on the account.
	if c.Counts["notes"] != 0 {
		t.Errorf("notes still counts %d", c.Counts["notes"])
	}
}

// A shared project is refused until it is unshared; a dry run says who
// it's shared with.
func TestUnsyncProject_SharedRefused(t *testing.T) {
	isolateProjectEnv(t)
	w := newRetractWorld(t, "team")
	dry, err := unsyncProjectSrv(w.owner, "team", true)
	if err != nil || len(dry.SharedWith) != 1 || dry.SharedWith[0] != "dan/team" || dry.Deleted != 1 {
		t.Fatalf("dry run = %+v, %v", dry, err)
	}
	if _, err := unsyncProjectSrv(w.owner, "team", false); err == nil || !strings.Contains(err.Error(), "unshare it first") {
		t.Fatalf("err = %v", err)
	}
	if c, _ := projectCountsSrv(w.owner); c.Counts["team"] != 1 {
		t.Errorf("a refused unsync changed the root: %v", c.Counts)
	}
}

// The default project is the memory in no project; share and delete
// events stay.
func TestUnsyncProject_Default(t *testing.T) {
	isolateProjectEnv(t)
	w := newRetractWorld(t)
	inNotes := addTestFact(t, w.owner, "in notes", "dan")
	if _, err := AddMembershipSrv(newTestLLM(), w.owner, string(inNotes), "notes", nil); err != nil {
		t.Fatal(err)
	}
	// An earlier unsync left an event in the root.
	if _, err := unsyncProjectSrv(w.owner, "notes", false); err != nil {
		t.Fatal(err)
	}
	before := len(rootEvents(t, w.owner, sync.IsOwnRootEvent))

	res, err := unsyncProjectSrv(w.owner, "default", false)
	if err != nil || res.Deleted != 1 || res.Project != "default" {
		t.Fatalf("unsync default = %+v, %v", res, err)
	}
	if c, _ := projectCountsSrv(w.owner); c.Counts["default"] != 0 {
		t.Errorf("default after = %v", c.Counts)
	}
	if after := len(rootEvents(t, w.owner, sync.IsOwnRootEvent)); after != before+1 {
		t.Errorf("own-root events %d → %d; want the earlier one kept and one delete event added", before, after)
	}
}

func TestUnsyncProject_BadName(t *testing.T) {
	isolateProjectEnv(t)
	w := newRetractWorld(t)
	if _, err := unsyncProjectSrv(w.owner, "../x", true); err == nil {
		t.Error("a bad name was accepted")
	}
}
