package store

// Metadata that crosses accounts. A fact's metadata mixes three kinds of
// keys: what the fact is (a share event's ids, an imported record's url),
// how its author captured it (session ids, import bookkeeping, capture
// stamps), and the author's private trail (distilled_from source ids,
// redaction marks, replica markers). Only the first kind belongs to
// anyone else. Both lists below are allowlists, so a key added later stays
// with its author until someone decides it may travel.

// audienceKeys are the metadata keys a reader in another account may see.
var audienceKeys = map[string]bool{
	// Share bookkeeping: the space log's events and a shared fact's title.
	"kind": true, "event": true, "fact_ids": true, "count": true, "actor": true, "title": true,

	// An imported record's own fields (a GitHub pull request, issue or
	// review). They say what the record is, as its source publishes it,
	// and the synthesis model reads them to tell records apart. Fields
	// that name the importer's machine (source_file, path, workspace) are
	// not among them.
	"repo": true, "number": true, "type": true, "url": true,
	"parent_type": true, "parent_number": true, "state": true, "author": true,
	"labels": true, "review_state": true, "reviewers": true, "subject_title": true,
}

// AudienceMetadata returns the part of meta a reader in another account
// may see (nil when none is).
func AudienceMetadata(meta map[string]string) map[string]string {
	return keep(meta, func(k string) bool { return audienceKeys[k] })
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
	return keep(meta, Travels)
}

// Travels reports whether a metadata key may travel into another
// account's root (see WireMetadata).
func Travels(k string) bool {
	return audienceKeys[k] || k == AuthorStampKey || k == ReplicaClaimKey
}

func keep(meta map[string]string, ok func(string) bool) map[string]string {
	var out map[string]string
	for k, v := range meta {
		if !ok(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(meta))
		}
		out[k] = v
	}
	return out
}
