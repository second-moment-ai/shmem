package collab

import (
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/types"
)

// maxArrivals bounds the facts one sweep reads; firstLookback is how
// far back the first sweep on a machine looks.
const (
	maxArrivals   = 500
	firstLookback = 24 * time.Hour
)

// Writer stores a new fact (and queues it for push).
type Writer func(types.Fact) error

// Sweep reads the facts that arrived since the last sweep and queues
// the nudges and conflicts addressed to me for push to deliver.
// Conflicts are found by push's judge (see Escalate), not here. me holds
// this user's names (the account, and the author stamp if it differs).
//
// It returns how many notes it queued for delivery (see internal/push).
func Sweep(memDB *db.MemoryDB, me []string) (int, error) {
	st := loadState()
	cursor := st.Cursor
	var notBefore time.Time
	if !st.Started {
		// First sweep on this machine: look back a day, not forever.
		notBefore = time.Now().Add(-firstLookback)
	}
	facts, _, next, err := memDB.Store.FactsReceivedAfter(cursor, 0, time.Time{}, notBefore, maxArrivals, "")
	if err != nil {
		return 0, fmt.Errorf("collab sweep: %w", err)
	}

	var notes []push.Note
	for _, f := range facts {
		if IsMine(f, me) || !IsCollab(f) || !Addressed(f, me) {
			continue
		}
		followUp := false
		for _, id := range List(f.Metadata[MetaRe]) {
			if p, err := memDB.Get(types.FactID(id)); err == nil && p != nil && IsCollab(*p) {
				followUp = true
			}
		}
		notes = append(notes, noteFor(f, followUp))
	}
	if err := deliver(notes); err != nil {
		return 0, err
	}
	return len(notes), update(func(s *State) {
		s.Cursor = next
		s.Started = true
	})
}

// FlaggedIDs is every fact id some conflict thread names.
func FlaggedIDs(memDB *db.MemoryDB) map[string]bool {
	out := map[string]bool{}
	existing, err := memDB.Store.AllMatchingMeta(types.MetaFilter{MetaKind: {KindConflict}}, nil)
	if err != nil {
		return out
	}
	for _, e := range existing {
		for _, r := range List(e.Metadata[MetaRe]) {
			out[r] = true
		}
	}
	return out
}

// Flagged reports whether a conflict thread (written here or by a
// teammate) already names fact id, so push's judge leaves it alone
// instead of raising the same clash again in every session.
func Flagged(memDB *db.MemoryDB, id types.FactID) bool {
	existing, err := memDB.Store.AllMatchingMeta(types.MetaFilter{MetaKind: {KindConflict}}, nil)
	if err != nil {
		return true
	}
	for _, e := range existing {
		for _, r := range List(e.Metadata[MetaRe]) {
			if r == string(id) {
				return true
			}
		}
	}
	return false
}

// Escalate turns a clash push's judge found between something I said
// (mine) and a teammate's fact (theirs) into a conflict thread: a fact
// in the project holding mine, addressed to the teammate, so their agent
// hears about it and either side can resolve it. It returns the note for
// my agent, which replaces the judge's own: same words, but kind
// conflict and pointing at the thread.
func Escalate(theirs, mine types.Fact, why string, write Writer) (push.Note, error) {
	why = Snippet(why, 300)
	them := Author(theirs)
	f := types.Fact{
		ID:     types.NewFactID(),
		Source: types.SourceLLM,
		Content: fmt.Sprintf("Possible conflict between %s's note and %s's: %s",
			them, Author(mine), why),
		Project: mine.Project,
		Metadata: map[string]string{
			MetaKind: KindConflict,
			MetaTo:   them,
			MetaRe:   string(theirs.ID) + "," + string(mine.ID),
		},
	}
	if write != nil {
		if err := write(f); err != nil {
			return push.Note{}, err
		}
	}
	return conflictNote(f.ID, why), nil
}
