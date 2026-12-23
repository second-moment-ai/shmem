// Package collab is a PROTOTYPE of agent-to-agent collaboration on top
// of shared projects: nudges, their follow-ups, and conflict detection.
//
// The whole design is three ideas, each reusing what sharing already has:
//
//   - A nudge is an ordinary fact in a shared project, tagged with
//     metadata that travels (shared.kind, shared.to, shared.re). There is
//     no new storage, transport or permission: whoever can read the
//     project can read the nudge, and sync carries it.
//   - A follow-up is another nudge whose shared.re names the one it
//     answers. Facts stay immutable: a thread's state (open, resolved) is
//     read from the replies, never written onto the first nudge.
//   - Conflict detection runs on the receiving machine after a pull: each
//     teammate fact that just arrived is checked against the reader's own
//     shared facts most related to it (keyword recall, then one model
//     call). A contradiction becomes a conflict nudge addressed to the
//     teammate, and a note for the reader.
//
// Delivery is push's (internal/push): what arrived for this user waits
// in push's user queue, and the next prompt or tool-use hook of any
// session hands it to the agent, logged with push's other notes.
package collab

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Metadata keys. All start with types.SharedKeyPrefix, so they travel
// with the fact into every account it is shared with.
const (
	MetaKind   = types.SharedKeyPrefix + "kind"   // KindNudge or KindConflict
	MetaTo     = types.SharedKeyPrefix + "to"     // comma-separated account names
	MetaRe     = types.SharedKeyPrefix + "re"     // comma-separated fact ids this is about
	MetaStatus = types.SharedKeyPrefix + "status" // StatusResolved on a reply that closes the thread
)

// Kinds and statuses.
const (
	KindNudge      = "nudge"
	KindConflict   = "conflict"
	StatusResolved = "resolved"
)

// IsCollab reports whether f is a nudge or a conflict.
func IsCollab(f types.Fact) bool {
	k := f.Metadata[MetaKind]
	return k == KindNudge || k == KindConflict
}

// List splits a comma-separated metadata value.
func List(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Author is the account a fact belongs to.
func Author(f types.Fact) string {
	if f.OwnerUser != "" {
		return f.OwnerUser
	}
	return f.CallerUser
}

// Addressed reports whether f is addressed to any of names.
func Addressed(f types.Fact, names []string) bool {
	for _, to := range List(f.Metadata[MetaTo]) {
		for _, n := range names {
			if n != "" && strings.EqualFold(to, n) {
				return true
			}
		}
	}
	return false
}

// IsMine reports whether f was written by any of names.
func IsMine(f types.Fact, names []string) bool {
	a := Author(f)
	for _, n := range names {
		if n != "" && a == n {
			return true
		}
	}
	return false
}

// Snippet shortens s to one line of at most n runes.
func Snippet(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
