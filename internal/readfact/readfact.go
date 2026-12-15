// Package readfact holds the label that marks a fact as a read (an agent
// asking shmem for memory) and the rule recall and ask apply to it.
//
// # The rule
//
// A read is labelled shmem_kind=read. Recall and ask leave out facts
// labelled shmem_kind=read unless the caller filters for them (metadata
// {"shmem_kind": "read"}), so a read never competes with the facts it was
// answered from.
//
// Why: stored unlabelled, reads rank highly for later questions on the same
// topic, and recall answers "the user asked about X" or returns an answer
// frozen at capture time instead of the facts about X (corpus
// self-pollution). Labelled, they stay out of the way and remain
// answerable on purpose: "when did I last ask about X?".
//
// The label is under a shmem_ key (see types.ReservedMetaPrefix), not a
// key a user or agent may write: a user's own fact tagged kind=read is
// theirs, and recall returns it like any other.
package readfact

import (
	"github.com/second-moment-ai/shmem/internal/types"
)

// Key is the metadata key the label lives under; Kind is its value on a
// read fact.
const (
	Key  = types.ReservedMetaPrefix + "kind"
	Kind = "read"
)

// Excluded returns the facts a read with metadata filter meta leaves out
// by default: the read facts, unless meta filters on Key itself, in which
// case the caller has said which kinds it wants ({"shmem_kind": "read"}
// for reads only) and nothing is left out. A filter on any other key,
// kind included, keeps the default. It is the one place recall and ask
// decide the default; nil means exclude nothing.
func Excluded(meta types.MetaFilter) types.MetaFilter {
	if _, ok := meta[Key]; ok {
		return nil
	}
	return types.MetaFilter{Key: {Kind}}
}

// IsRead reports whether a fact's metadata carries the read label.
func IsRead(meta map[string]string) bool { return meta[Key] == Kind }

// Label puts the read label on meta, allocating it if nil, and returns it.
func Label(meta map[string]string) map[string]string {
	if meta == nil {
		meta = map[string]string{}
	}
	meta[Key] = Kind
	return meta
}
