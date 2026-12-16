package store

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Metadata that crosses accounts. A fact's metadata mixes three kinds of
// keys: what the fact is (a share event's ids, an imported record's url),
// how its author captured it (session ids, import bookkeeping, capture
// stamps), and the author's private trail (distilled_from source ids,
// redaction marks, replica markers). Only the first kind belongs to
// anyone else. Both lists below are allowlists, so a key added later stays
// with its author until someone decides it may travel. A writer marks its
// own keys as the first kind with SharedKeyPrefix.

// audienceKeys are the metadata keys a reader in another account may see.
var audienceKeys = map[string]bool{
	// Share bookkeeping: the space log's events and a shared fact's title.
	// The new name of a share event's kind travels too, for that value
	// alone (see isShareEventKind).
	"kind": true, "event": true, "fact_ids": true, "count": true, "actor": true, "title": true,

	// A narrated share's lines (types.MetaNarrated). The mark is what
	// tells a reader a line is shmem's paraphrase rather than the
	// speaker's own words; without it a teammate's ask quotes a narrated
	// line as something the author said. The narration's title stays
	// home: it is model-written text the share filters, which read only
	// content, never check.
	"narrated": true,

	// An imported record's own fields (a GitHub pull request, issue or
	// review). They say what the record is, as its source publishes it,
	// and the synthesis model reads them to tell records apart. Fields
	// that name the importer's machine (source_file, path, workspace) are
	// not among them.
	"repo": true, "number": true, "type": true, "url": true,
	"parent_type": true, "parent_number": true, "state": true, "author": true,
	"labels": true, "review_state": true, "reviewers": true, "subject_title": true,
}

// SharedKeyPrefix marks a metadata key its writer wants to travel with
// the fact: "shared.branch" reaches every account the fact is shared
// with, where a bare "branch" stays with its author. It is how an
// application annotates facts for their audience without shmem knowing
// its keys.
const SharedKeyPrefix = "shared."

// Visible reports whether a reader in another account may see a metadata
// key: shmem's own audience keys, and any key under SharedKeyPrefix.
func Visible(k string) bool {
	return audienceKeys[k] || (strings.HasPrefix(k, SharedKeyPrefix) && len(k) > len(SharedKeyPrefix))
}

// isShareEventKind reports whether k=v is a share event's kind under its
// new name (types.MetaKind). It crosses accounts as the legacy kind
// does, so a reader's sweep knows a share event by either name; the key's
// other values (a read's label) stay with their owner, and a writer in
// another account cannot set them in its root.
func isShareEventKind(k, v string) bool {
	return k == types.MetaKind && v == types.KindShareEvent
}

// VisibleEntry reports whether a reader in another account may see
// metadata key k with value v: a Visible key, or a share event's kind.
func VisibleEntry(k, v string) bool { return Visible(k) || isShareEventKind(k, v) }

// TravelsEntry reports whether metadata key k with value v may travel
// into another account's root: a key that Travels, or a share event's
// kind.
func TravelsEntry(k, v string) bool { return Travels(k) || isShareEventKind(k, v) }

// AudienceMetadata returns the part of meta a reader in another account
// may see (nil when none is).
func AudienceMetadata(meta map[string]string) map[string]string {
	return keep(meta, VisibleEntry)
}

// WireMetadata returns the part of meta that may travel with a fact into
// another account's root: what its audience may see, plus the two keys
// the receiving server reads to place it — the author's device stamp
// (AuthorStampKey) and the replica claim (ReplicaClaimKey). Everything
// else stays with the author: capture bookkeeping (session_id, turn_idx,
// conversation_id, composer_name, imported_from), provenance stamps
// (stamp_*), distilled_from and its count, the share filters' redacted_by,
// and local markers (via, dedup_key).
func WireMetadata(meta map[string]string) map[string]string {
	return keep(meta, TravelsEntry)
}

// Travels reports whether a metadata key may travel into another
// account's root (see WireMetadata).
func Travels(k string) bool {
	return Visible(k) || k == AuthorStampKey || k == ReplicaClaimKey
}

func keep(meta map[string]string, ok func(k, v string) bool) map[string]string {
	var out map[string]string
	for k, v := range meta {
		if !ok(k, v) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(meta))
		}
		out[k] = v
	}
	return out
}
