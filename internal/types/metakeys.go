package types

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Metadata keys shmem writes for itself.
//
// Fact metadata belongs to whoever wrote the fact: shmem never hides,
// overwrites or reinterprets a key a user or agent chose. A new key that
// shmem writes for its own bookkeeping therefore starts with
// ReservedMetaPrefix (shmem_kind, shmem_read_tool, …), and agent-facing
// writes (add_memory, add_memory_batch, `shmem add --batch`) refuse
// client metadata under that prefix (CheckClientMetaKeys). Replication
// of facts already stored carries them unchanged: sync's own write path
// (the server's replicate_memory tools, which sync push, the first
// upload at sign-in and `shmem push --all` use) and the server's ingest
// of those. Until clients from v0.3.52 and earlier are no longer
// supported, the server also accepts the keys on their sync pushes
// through add_memory and add_memory_batch (mcpserver's legacySyncPush).
//
// Keys shmem wrote before this convention keep their names for
// compatibility with stores and clients already in use; they are legacy,
// not a pattern to follow: session_id, caller_user, caller_agent, via,
// author_stamp, replica, the stamp_* provenance stamps, origin, narrated,
// narrated_from, distilled_from, redacted_by, the share event's event
// keys (event, fact_ids, count, actor, unsynced_project), the import
// keys, the transcript and subagent keys, and the message-tree keys
// (subagent.go). Three legacy keys that collide with metadata users set
// themselves are moving to shmem_ names (MetaKind, MetaEditedFrom,
// MetaCapture, below).
const ReservedMetaPrefix = "shmem_"

// ErrReservedMetaKey is returned for client metadata that uses a key
// reserved for shmem.
var ErrReservedMetaKey = errors.New("metadata keys starting with " + ReservedMetaPrefix + " are reserved for shmem")

// CheckClientMetaKeys refuses metadata a client supplied on an
// agent-facing write when any key starts with ReservedMetaPrefix. The
// error wraps ErrReservedMetaKey and names the keys.
func CheckClientMetaKeys(meta map[string]string) error {
	var bad []string
	for k := range meta {
		if strings.HasPrefix(k, ReservedMetaPrefix) {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%w: %s", ErrReservedMetaKey, strings.Join(bad, ", "))
}

// Legacy keys moving to shmem_ names. kind, edited_from and capture are
// keys users also set for themselves, and shmem read them as its own: a
// user fact tagged kind=share-event was taken for sharing bookkeeping.
// The move takes two releases, because releases up to v0.3.52 read only
// the old names.
//
// Phase 1 (the release after v0.3.52): writers set both the new key and
// the old one (an old key the fact already holds is left as it is), so
// an older binary still understands a new fact; readers accept either,
// preferring the new key's value (IsShareEvent, EditedFrom, Capture).
//
// Phase 2 (the release after phase 1, once binaries that read only the
// old names are no longer supported): writers stop setting the old key.
// Readers keep accepting it until every fact that carries only the old
// key is relabelled: a one-time backfill on upgrade, and a label added
// as each such fact is written (sync from an older client, an import of
// an old snapshot), as the read label is (internal/readfact). It must
// relabel only facts shmem wrote, which it can tell by more than the
// key: a share event's "[share-event]" content and tool source, an
// edited copy's distilled_from naming the same one fact, an
// AskUserQuestion answer's tool-call metadata. Only then can readers
// ignore the old keys, and a user's own kind, edited_from and capture
// stop meaning anything to shmem.
const (
	// MetaKind is shmem's kind of a fact it writes for itself: "read" on
	// a read (internal/readfact), KindShareEvent on a share event.
	// Legacy name: LegacyMetaKind, for share events only.
	MetaKind       = ReservedMetaPrefix + "kind"
	LegacyMetaKind = "kind"
	// KindShareEvent marks a share event: sharing and sync bookkeeping
	// (a share, unshare, delete or unsync), not a memory.
	KindShareEvent = "share-event"

	// MetaEditedFrom names the one fact an edited share stands in for.
	MetaEditedFrom       = ReservedMetaPrefix + "edited_from"
	LegacyMetaEditedFrom = "edited_from"

	// MetaCapture says how a user fact was captured when it is not a
	// message the user typed: add_memory (an agent's note),
	// session_digest, ask_user_question (an answer the user picked).
	MetaCapture       = ReservedMetaPrefix + "capture"
	LegacyMetaCapture = "capture"
)

// IsShareEvent reports whether meta marks a share event, under either
// name.
func IsShareEvent(meta map[string]string) bool {
	return meta[MetaKind] == KindShareEvent || meta[LegacyMetaKind] == KindShareEvent
}

// EditedFrom is the fact an edited share stands in for, from meta: the
// new key's value, else the legacy key's, else "".
func EditedFrom(meta map[string]string) string {
	return preferNew(meta, MetaEditedFrom, LegacyMetaEditedFrom)
}

// Capture is how a user fact was captured, from meta: the new key's
// value, else the legacy key's, else "" (a message the user typed).
func Capture(meta map[string]string) string { return preferNew(meta, MetaCapture, LegacyMetaCapture) }

// MarkShareEvent marks meta, which must be non-nil, as a share event.
func MarkShareEvent(meta map[string]string) { setBoth(meta, MetaKind, LegacyMetaKind, KindShareEvent) }

// SetEditedFrom records in meta, which must be non-nil, the fact an
// edited share stands in for.
func SetEditedFrom(meta map[string]string, id string) {
	setBoth(meta, MetaEditedFrom, LegacyMetaEditedFrom, id)
}

// SetCapture records in meta, which must be non-nil, how a user fact was
// captured.
func SetCapture(meta map[string]string, how string) {
	setBoth(meta, MetaCapture, LegacyMetaCapture, how)
}

func preferNew(meta map[string]string, key, legacy string) string {
	if v := meta[key]; v != "" {
		return v
	}
	return meta[legacy]
}

// setBoth sets key, and legacy too unless meta already holds a value
// there, which may be the user's own.
func setBoth(meta map[string]string, key, legacy, v string) {
	meta[key] = v
	if meta[legacy] == "" {
		meta[legacy] = v
	}
}
