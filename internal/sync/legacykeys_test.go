package sync

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// withKindNamed is ev with its share-event kind under the given names
// only (see types.MetaKind).
func withKindNamed(ev types.Fact, names ...string) types.Fact {
	meta := map[string]string{}
	for k, v := range ev.Metadata {
		if k != types.MetaKind && k != types.LegacyMetaKind {
			meta[k] = v
		}
	}
	for _, k := range names {
		meta[k] = types.KindShareEvent
	}
	ev.Metadata = meta
	return ev
}

// Sync reads a share event by either name of its kind: a delete or
// unsync event, and an unshare a space sweep applies, written by this
// release (both names), an older one (the legacy name) or a later one
// (the new name alone). A fact whose own kind is something else is none
// of these.
func TestShareEventsByEitherKindName(t *testing.T) {
	for _, names := range [][]string{{types.LegacyMetaKind}, {types.MetaKind}, {types.MetaKind, types.LegacyMetaKind}} {
		del := withKindNamed(deleteEvent("sam", "f1"), names...)
		if !IsDeleteEvent(del) || !IsOwnRootEvent(del) {
			t.Errorf("%v: delete event not recognised", names)
		}
		unsync := withKindNamed(types.Fact{Metadata: map[string]string{"event": UnsyncEvent}}, names...)
		if !IsUnsyncEvent(unsync) {
			t.Errorf("%v: unsync event not recognised", names)
		}

		memDB := openTestDB(t)
		const space = "dan/team-memories"
		replica := insertWithMembership(t, memDB, "dan's shared note", "dan", space, store.ViaSweep)
		event := withKindNamed(unshareEvent([]types.FactID{replica}, time.Now().Add(time.Minute)), names...)
		if removed := ApplyShareEvents(memDB, space, []types.Fact{event}); removed != 1 {
			t.Errorf("%v: unshare removed %d, want 1", names, removed)
		}
	}
	user := types.Fact{Metadata: map[string]string{"kind": "journal", "event": DeleteEvent, "fact_ids": "f1"}}
	if IsDeleteEvent(user) {
		t.Error("a user fact with its own kind was taken for a delete event")
	}
}
