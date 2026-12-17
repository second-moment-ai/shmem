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
// writes (add_memory, add_memory_batch, POST /v1/memories, add_membership
// on a local stdio server, `shmem add --batch`) refuse client metadata
// under that prefix (CheckClientMetaKeys), whatever the dedup_key.
// Replication of facts already stored carries them unchanged: sync's own
// write path (a hosted server's replicate_memory tools, which sync push,
// the first upload at sign-in and `shmem push --all` use), the sharing
// clients' add_membership payloads to a hosted server, and the server's
// ingest of those. Until clients from v0.3.52 and earlier are no longer
// supported, a hosted server also accepts the keys on their sync pushes
// through add_memory and add_memory_batch (mcpserver's legacySyncPush).
//
// Keys shmem wrote before this convention keep their names for
// compatibility with stores and clients already in use; they are legacy,
// not a pattern to follow: session_id, caller_user, caller_agent, via,
// author_stamp, replica, the stamp_* provenance stamps, capture, origin,
// narrated, narrated_from, distilled_from, edited_from, redacted_by,
// kind=share-event and its event keys, the import keys, the transcript and
// subagent keys, and the message-tree keys (subagent.go).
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
