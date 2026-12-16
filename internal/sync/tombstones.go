package sync

import (
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ApplyShareEvents processes just-pulled facts for retractions: an
// unshare event (a share event, types.IsShareEvent, with event=unshare)
// removes the local membership of the facts it names (fact_ids is a
// comma-joined id list) from the space it was shared into, then applies
// the refcount rule — a replica (ViaKey-marked fact) with no memberships left is
// deleted. Locally-authored facts are never deleted by membership
// changes, and the event fact itself is kept: it IS the audience-
// visible record of the retraction (it carries only ids/counts/actors,
// never content snippets, so a retracted fact leaves no residue in it).
//
// Two guards keep remote-controlled event metadata from over-reaching:
// the refcount delete fires only for ids whose membership THIS event
// actually removed (an id never in the space stays untouched), and a
// retraction older than the fact's current membership is skipped — a
// historical unshare replayed on a first sweep must not undo a
// re-share (the membership row postdating it is the newer truth).
//
// ref names the space the events arrived from ("owner/name" for a
// swept foreign space); empty means "use each event's own project"
// (the own-root pull path). Returns how many memberships were removed.
func ApplyShareEvents(memDB *db.MemoryDB, ref string, pulled []types.Fact) int {
	removed := 0
	for _, f := range pulled {
		if !types.IsShareEvent(f.Metadata) {
			continue
		}
		if f.Metadata["event"] != "unshare" {
			continue
		}
		space := ref
		if space == "" {
			space = f.Project
		}
		if space == "" {
			continue
		}
		for _, id := range strings.Split(f.Metadata["fact_ids"], ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if membershipNewerThan(memDB, types.FactID(id), space, f.Timestamp) {
				continue // re-shared after this retraction: keep it
			}
			ok, err := memDB.Store.RemoveMembership(types.FactID(id), space)
			if err != nil || !ok {
				continue // not in this space: nothing this event may touch
			}
			removed++
			_, _ = memDB.Store.DeleteIfOrphanReplica(types.FactID(id))
		}
	}
	if removed > 0 {
		memDB.Save()
	}
	return removed
}

// membershipNewerThan reports whether the fact's membership in space
// postdates ts (with a small tolerance for same-batch clock jitter
// between the event fact's timestamp and the membership row).
func membershipNewerThan(memDB *db.MemoryDB, id types.FactID, space string, ts time.Time) bool {
	ms, err := memDB.Store.MembershipsOf(id)
	if err != nil {
		return false
	}
	for _, m := range ms {
		if m.Project == space && m.TS.After(ts.Add(2*time.Second)) {
			return true
		}
	}
	return false
}
