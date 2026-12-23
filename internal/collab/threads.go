package collab

import (
	"sort"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Thread is a nudge or conflict and the follow-ups that answer it,
// oldest first. Its state is read from the follow-ups: a thread is
// resolved once any of them says so.
type Thread struct {
	Root    types.Fact
	Replies []types.Fact
}

// Resolved reports whether a follow-up closed the thread.
func (t Thread) Resolved() bool {
	for _, r := range t.Replies {
		if r.Metadata[MetaStatus] == StatusResolved {
			return true
		}
	}
	return false
}

// Last is the thread's latest fact.
func (t Thread) Last() types.Fact {
	if len(t.Replies) > 0 {
		return t.Replies[len(t.Replies)-1]
	}
	return t.Root
}

// Participants are the thread's authors and addressees.
func (t Thread) Participants() map[string]bool {
	out := map[string]bool{}
	for _, f := range append([]types.Fact{t.Root}, t.Replies...) {
		out[Author(f)] = true
		for _, to := range List(f.Metadata[MetaTo]) {
			out[to] = true
		}
	}
	return out
}

// AwaitingFrom is who the thread waits on: the addressees of its last
// fact, while it is open.
func (t Thread) AwaitingFrom() []string {
	if t.Resolved() {
		return nil
	}
	return List(t.Last().Metadata[MetaTo])
}

// Threads reads every nudge and conflict this store holds into threads,
// newest activity first.
func Threads(memDB *db.MemoryDB) ([]Thread, error) {
	facts, err := memDB.Store.AllMatchingMeta(types.MetaFilter{MetaKind: {KindNudge, KindConflict}}, nil)
	if err != nil {
		return nil, err
	}
	byID := map[types.FactID]types.Fact{}
	for _, f := range facts {
		byID[f.ID] = f
	}
	// A fact's parent is the first collab fact its re names.
	parent := func(f types.Fact) (types.FactID, bool) {
		for _, id := range List(f.Metadata[MetaRe]) {
			if _, ok := byID[types.FactID(id)]; ok {
				return types.FactID(id), true
			}
		}
		return "", false
	}
	root := func(f types.Fact) types.FactID {
		seen := map[types.FactID]bool{}
		for {
			p, ok := parent(f)
			if !ok || seen[p] {
				return f.ID
			}
			seen[p] = true
			f = byID[p]
		}
	}
	threads := map[types.FactID]*Thread{}
	sort.Slice(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
	for _, f := range facts {
		r := root(f)
		t := threads[r]
		if t == nil {
			t = &Thread{Root: byID[r]}
			threads[r] = t
		}
		if f.ID != r {
			t.Replies = append(t.Replies, f)
		}
	}
	out := make([]Thread, 0, len(threads))
	for _, t := range threads {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last().Timestamp.After(out[j].Last().Timestamp) })
	return out, nil
}

// IDs are the ids of every fact in the thread.
func (t Thread) IDs() []string {
	ids := []string{string(t.Root.ID)}
	for _, r := range t.Replies {
		ids = append(ids, string(r.ID))
	}
	return ids
}

// Find returns the thread holding id (as its root or a reply).
func Find(threads []Thread, id types.FactID) (Thread, bool) {
	for _, t := range threads {
		if t.Root.ID == id {
			return t, true
		}
		for _, r := range t.Replies {
			if r.ID == id {
				return t, true
			}
		}
	}
	return Thread{}, false
}
