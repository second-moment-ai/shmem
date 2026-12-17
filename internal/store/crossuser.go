package store

import "github.com/second-moment-ai/shmem/internal/types"

// Metadata that crosses accounts. A fact's metadata mixes three kinds of
// keys: what the fact is (a share event's ids, an imported record's url),
// how its author captured it (session ids, import bookkeeping, capture
// stamps), and the author's private trail (distilled_from source ids,
// redaction marks, replica markers). Only the first kind belongs to
// anyone else. The metadata key registry (internal/types/metakeys.go)
// says which keys travel, and with which values; a key it doesn't list
// stays with its author until someone decides it may travel. A writer
// marks its own keys as the first kind with SharedKeyPrefix.
//
// kind travels, except shmem's own reads (kind=read), which never leave
// their owner's account.

// SharedKeyPrefix marks a metadata key its writer wants to travel with
// the fact (see types.SharedKeyPrefix).
const SharedKeyPrefix = types.SharedKeyPrefix

// VisibleEntry reports whether a reader in another account may see
// metadata entry k=v (types.TravelAudience).
func VisibleEntry(k, v string) bool {
	return types.MetaTravelOf(k, v) == types.TravelAudience
}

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
// local markers (via, dedup_key), and a read's label.
func WireMetadata(meta map[string]string) map[string]string {
	return keep(meta, TravelsEntry)
}

// TravelsEntry reports whether metadata entry k=v may travel into another
// account's root (see WireMetadata).
func TravelsEntry(k, v string) bool {
	return types.MetaTravelOf(k, v) != types.TravelHome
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
