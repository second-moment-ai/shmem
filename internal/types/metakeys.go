package types

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// The metadata key registry.
//
// A fact's metadata is one free-form map of strings, written by shmem's
// own code (capture, sync, sharing, imports) and by its callers: agents
// through add_memory, skills, users, scripts and teammates. Most keys are
// the caller's to choose and shmem never reads them. A few shmem acts on
// (a share event's kind decides what a sync pull does with it) or vouches
// for (caller_user names who wrote the fact). If a caller could set those,
// it could forge them: plant a read label, claim another author, mark a
// fact as distilled from facts it was never made from. The registry below
// lists every such key, and nothing else. The rule is to reserve what
// shmem acts on or vouches for and leave descriptive keys free; there is
// no key prefix, so a new key shmem writes for itself is unprefixed and
// specific (read_tool, not tool) and gets an entry here.
//
// Each entry has a class:
//
//   - Stamped (MetaStamped): shmem sets the key from context it trusts
//     (the bearer token, the machine, the sync path). A caller's value is
//     dropped without an error, since shmem's own is about to replace it
//     or the key has no meaning on a new write.
//   - Reserved key (MetaReservedKey): shmem writes the key as part of a
//     flow of its own (capture, distillation, narration, the share
//     filters). A caller that sets it is refused with an error naming it.
//   - Reserved value (MetaReservedValue): the key is free, but some of
//     its values are shmem's. kind=share-event and kind=read are refused;
//     kind=feedback, kind=bug-report and any other value are the
//     caller's. For one release shmem_kind=read, the read label's
//     earlier spelling, is refused too.
//   - Free: any key not in the registry, and the entries with class
//     MetaFree, which are here to say whether they travel (the
//     provenance stamps stay with the fact's owner).
//
// CheckClientMeta applies the classes at every caller-facing write:
// add_memory and the HTTP API's POST /v1/memories, add_memory_batch,
// add_membership with a fact payload on a local stdio server, and
// `shmem add --batch`. Replication of a fact already stored keeps its
// metadata as stored, since shmem wrote it: sync's replicate_memory tools,
// a sharing client's add_membership payload to a hosted server, and, for
// one release, the sync pushes of clients from v0.3.52 and earlier
// (mcpserver's legacySyncPush). Importing a snapshot of the user's own
// store drops the stamped keys and keeps the rest, the provenance stamps
// included (cli/import_snapshot.go).
//
// Each entry also says whether the key travels with a fact into another
// account's root (MetaTravel); internal/store's crossuser.go reads that.
// A key with no entry stays with its author unless it starts with
// SharedKeyPrefix.
//
// Keys examined and left free: client (written by some capture
// integrations; shmem never reads it), shmem_version (written by skills),
// topic, and the capture bookkeeping that
// shmem writes but neither acts on nor vouches for (turn_idx,
// conversation_id, …). imported_from is free too: import dedup reads it
// only on a fact that also has session_id, a reserved key, so on a fact a
// caller wrote it changes nothing. A share event's companion keys
// (event, fact_ids, count, actor, unsynced_project) need no reservation:
// every reader checks kind=share-event first, and that value is reserved.
//
// A test keeps this list complete for shmem's own code:
// TestMetaKeysRegistered (metakeys_guard_test.go) reads the module's
// source and fails on a metadata key that has neither an entry here nor
// a line in its list of descriptive keys, the free keys shmem writes. A
// new key shmem writes needs one or the other. It also fails on a value
// shmem's code compares kind with or sets it to that is neither reserved
// here nor in its list of free values. The test reads syntax, not types,
// so its comment says what it can miss.

// MetaClass is how a caller-facing write treats a metadata key.
type MetaClass int

const (
	// MetaFree keys are the caller's.
	MetaFree MetaClass = iota
	// MetaStamped keys are set by shmem from trusted context; a caller's
	// value is dropped.
	MetaStamped
	// MetaReservedKey keys are written only by shmem; a caller that sets
	// one is refused.
	MetaReservedKey
	// MetaReservedValue keys are free except for the values listed in
	// the entry, which a caller may not set.
	MetaReservedValue
)

// MetaTravel says whether a metadata key goes with a fact into another
// account's root.
type MetaTravel int

const (
	// TravelHome keys stay with the fact's author.
	TravelHome MetaTravel = iota
	// TravelWire keys go with the fact to the receiving server, which
	// reads them to place it, but are never shown to a reader there.
	TravelWire
	// TravelAudience keys go with the fact and readers in other accounts
	// see them.
	TravelAudience
)

// MetaValue is a reserved value of a MetaReservedValue key, and whether
// a fact carrying it travels with that value.
type MetaValue struct {
	Value  string
	Travel MetaTravel
}

// MetaKey is one registry entry.
type MetaKey struct {
	// Key is the metadata key, or with Prefix set, the start of every key
	// the entry covers (a key longer than the prefix).
	Key    string
	Prefix bool
	Class  MetaClass
	// Values are the reserved values of a MetaReservedValue key.
	Values []MetaValue
	// Travel is whether the key travels to other accounts; for a
	// MetaReservedValue key, with any value not in Values.
	Travel MetaTravel
	// ServerOnly marks a stamped key that the server storing a fact sets
	// on every write, replication included: who wrote it (from the bearer
	// token) and how it arrived. A replicated copy's value is dropped too.
	ServerOnly bool
}

// SharedKeyPrefix marks a metadata key its writer wants to travel with
// the fact: "shared.branch" reaches every account the fact is shared
// with, where a bare "branch" stays with its author. It is how an
// application annotates facts for their audience without shmem knowing
// its keys.
const SharedKeyPrefix = "shared."

// Metadata keys of the registry that shmem's code names in more than one
// package.
const (
	MetaKind      = "kind"
	MetaDedupKey  = "dedup_key"
	MetaImportKey = "import_key"
	// MetaSnapshotID is a snapshot-imported fact's id in the store that
	// exported it. A later snapshot import reads it to point a child's
	// parent_fact_id at the fact (cli/import_snapshot.go), so only that
	// import sets it.
	MetaSnapshotID = "snapshot_id"

	// KindShareEvent is kind's value on a share event (a share, an
	// unshare, a delete or unsync event), which sync pulls act on.
	KindShareEvent = "share-event"
	// KindRead is kind's value on a read: a capture of an agent asking
	// shmem for memory (internal/readfact). Recall and ask leave reads
	// out by default, and they never leave their owner's account.
	KindRead = "read"

	// MetaOldKind is the key the read label lived under in development
	// builds, before it moved to kind: shmem_kind=read. For one release
	// the store still takes that value as the read label: a write moves
	// it to kind (readfact.LabelCapture), so a fact a development build
	// labelled stays a read when it is synced in after the open's relabel
	// has run; every writable open moves it on a fact such a build wrote
	// straight to the store; and sharing refuses it until then
	// (readfact.Shareable).
	MetaOldKind = "shmem_kind"
)

// metaRegistry lists every key shmem acts on or vouches for, and the free
// keys that travel. See the comment at the top of the file.
var metaRegistry = []MetaKey{
	// Stamped. Identity and arrival, set by the server storing the fact.
	{Key: "caller_user", Class: MetaStamped, ServerOnly: true},
	{Key: "caller_agent", Class: MetaStamped, ServerOnly: true},
	{Key: "via", Class: MetaStamped, ServerOnly: true},
	// Sync's placement keys, set by the client that pushes a fact: the
	// replica claim, the author's device stamp and the capturing agent. A receiving server in
	// another account reads both to place the fact.
	{Key: "replica", Class: MetaStamped, Travel: TravelWire},
	{Key: AuthorStampKey, Class: MetaStamped, Travel: TravelWire},
	// The capturing agent on a sync push; the server moves it into
	// caller_agent (types.AuthorAgentKey) and doesn't store it.
	{Key: AuthorAgentKey, Class: MetaStamped, Travel: TravelWire},
	// Dedup and import bookkeeping. A snapshot import sets snapshot_id
	// from the record it reads and relinks the message tree by it.
	{Key: MetaDedupKey, Class: MetaStamped},
	{Key: MetaImportKey, Class: MetaStamped},
	{Key: MetaSnapshotID, Class: MetaStamped},

	// Free. The provenance stamps (stamps.go) record where a fact was
	// captured. shmem fills in the ones a write leaves out and keeps the
	// ones it carries (stamps.Merge), so a capture's stamps survive sync,
	// a batch load and a snapshot import. They stay with the fact's owner.
	{Key: StampPrefix, Prefix: true, Class: MetaFree, Travel: TravelHome},

	// Reserved keys. Capture and its message tree (subagent.go).
	{Key: "capture", Class: MetaReservedKey},
	{Key: "origin", Class: MetaReservedKey},
	{Key: "session_id", Class: MetaReservedKey},
	{Key: MetaTranscriptPath, Class: MetaReservedKey},
	{Key: MetaSubagentID, Class: MetaReservedKey},
	{Key: MetaMessageID, Class: MetaReservedKey},
	{Key: MetaParentMessageID, Class: MetaReservedKey},
	{Key: MetaToolUseID, Class: MetaReservedKey},
	{Key: MetaParentToolUseID, Class: MetaReservedKey},
	{Key: MetaResponseID, Class: MetaReservedKey},
	{Key: MetaPromptHash, Class: MetaReservedKey},
	{Key: MetaReplyHash, Class: MetaReservedKey},
	{Key: MetaParentFactID, Class: MetaReservedKey},
	// Sharing's derivations: what an edited, distilled, narrated or
	// redacted fact was made from. The narrated mark travels: it tells a
	// reader that a line is shmem's paraphrase rather than the speaker's
	// own words, so a teammate's ask doesn't quote it as said. The
	// narration's title stays home: it is model-written text the share
	// filters, which read only content, never check.
	{Key: "edited_from", Class: MetaReservedKey},
	{Key: "distilled_from", Class: MetaReservedKey},
	{Key: "distilled_count", Class: MetaReservedKey},
	{Key: MetaNarrated, Class: MetaReservedKey, Travel: TravelAudience},
	{Key: "narrated_from", Class: MetaReservedKey},
	{Key: "narration_title", Class: MetaReservedKey},
	{Key: "redacted_by", Class: MetaReservedKey},
	// The keys beside the read label (internal/readfact): which read it
	// was, its query, and what it returned. The label itself is kind=read,
	// below.
	{Key: "read_tool", Class: MetaReservedKey},
	{Key: "read_query", Class: MetaReservedKey},
	{Key: "read_returned", Class: MetaReservedKey},
	// The label's earlier key, for one release (MetaOldKind): the store
	// turns shmem_kind=read into kind=read, so a caller may not set that
	// value either. Any other value of the key is the caller's and stays
	// home.
	{Key: MetaOldKind, Class: MetaReservedValue, Values: []MetaValue{
		{Value: KindRead, Travel: TravelHome},
	}},

	// Reserved values. A share event travels with the space log it
	// belongs to; a read never leaves its owner's account.
	{Key: MetaKind, Class: MetaReservedValue, Travel: TravelAudience, Values: []MetaValue{
		{Value: KindShareEvent, Travel: TravelAudience},
		{Value: KindRead, Travel: TravelHome},
	}},

	// Free keys that travel. A share event's companions and a shared
	// fact's title.
	{Key: "event", Travel: TravelAudience},
	{Key: "fact_ids", Travel: TravelAudience},
	{Key: "count", Travel: TravelAudience},
	{Key: "actor", Travel: TravelAudience},
	{Key: "title", Travel: TravelAudience},
	// An imported record's own fields (a GitHub pull request, issue or
	// review). They say what the record is, as its source publishes it,
	// and the synthesis model reads them to tell records apart. Fields
	// that name the importer's machine (source_file, path, workspace) are
	// not among them.
	{Key: "repo", Travel: TravelAudience},
	{Key: "number", Travel: TravelAudience},
	{Key: "type", Travel: TravelAudience},
	{Key: "url", Travel: TravelAudience},
	{Key: "parent_type", Travel: TravelAudience},
	{Key: "parent_number", Travel: TravelAudience},
	{Key: "state", Travel: TravelAudience},
	{Key: "author", Travel: TravelAudience},
	{Key: "labels", Travel: TravelAudience},
	{Key: "review_state", Travel: TravelAudience},
	{Key: "reviewers", Travel: TravelAudience},
	{Key: "subject_title", Travel: TravelAudience},
	// A writer's own keys for its audience.
	{Key: SharedKeyPrefix, Prefix: true, Travel: TravelAudience},
}

var (
	metaByKey    = map[string]MetaKey{}
	metaByPrefix []MetaKey
)

func init() {
	for _, e := range metaRegistry {
		if e.Prefix {
			metaByPrefix = append(metaByPrefix, e)
			continue
		}
		if _, dup := metaByKey[e.Key]; dup {
			panic("types: metadata key registered twice: " + e.Key)
		}
		metaByKey[e.Key] = e
	}
}

// MetaRegistry returns a copy of the registry's entries.
func MetaRegistry() []MetaKey {
	out := make([]MetaKey, len(metaRegistry))
	copy(out, metaRegistry)
	return out
}

// LookupMetaKey returns the registry entry covering key k. An unlisted
// key is free and stays home: ok is false and the entry is
// MetaKey{Key: k}.
func LookupMetaKey(k string) (e MetaKey, ok bool) {
	if e, ok := metaByKey[k]; ok {
		return e, true
	}
	for _, e := range metaByPrefix {
		if strings.HasPrefix(k, e.Key) && len(k) > len(e.Key) {
			return e, true
		}
	}
	return MetaKey{Key: k}, false
}

// StampedMetaKey reports whether k is a stamped key (MetaStamped).
func StampedMetaKey(k string) bool {
	e, _ := LookupMetaKey(k)
	return e.Class == MetaStamped
}

// ServerOnlyMetaKey reports whether k is set only by the server storing a
// fact, so that a write's own value is dropped even on replication.
func ServerOnlyMetaKey(k string) bool {
	e, _ := LookupMetaKey(k)
	return e.ServerOnly
}

// ReservedMetaValue reports whether value v of key k is shmem's own: any
// value of a reserved key, or a listed value of a reserved-value key.
func ReservedMetaValue(k, v string) bool {
	e, _ := LookupMetaKey(k)
	switch e.Class {
	case MetaReservedKey:
		return true
	case MetaReservedValue:
		for _, rv := range e.Values {
			if rv.Value == v {
				return true
			}
		}
	}
	return false
}

// MetaTravelOf returns how far metadata entry k=v travels into another
// account (see MetaTravel).
func MetaTravelOf(k, v string) MetaTravel {
	e, _ := LookupMetaKey(k)
	for _, rv := range e.Values {
		if rv.Value == v {
			return rv.Travel
		}
	}
	return e.Travel
}

// ErrReservedMetaKey is returned for client metadata that sets a key, or
// a value, reserved for shmem.
var ErrReservedMetaKey = errors.New("reserved for shmem")

// CheckClientMeta applies the registry to metadata a caller supplied on
// a write (see the comment at the top of the file). It refuses metadata
// that sets a reserved key or a reserved value, with an error that wraps
// ErrReservedMetaKey and names each one; otherwise it returns the
// metadata minus the stamped keys, which shmem sets itself: the input
// itself when it has none, else a copy (the input is never modified).
func CheckClientMeta(meta map[string]string) (map[string]string, error) {
	var bad []string
	stamped := false
	for k, v := range meta {
		e, _ := LookupMetaKey(k)
		switch {
		case e.Class == MetaStamped:
			stamped = true
		case e.Class == MetaReservedKey:
			bad = append(bad, fmt.Sprintf("key %q", k))
		case e.Class == MetaReservedValue && ReservedMetaValue(k, v):
			bad = append(bad, fmt.Sprintf("%s=%q", k, v))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return nil, fmt.Errorf("metadata %s: %w", strings.Join(bad, ", "), ErrReservedMetaKey)
	}
	if !stamped {
		return meta, nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		if !StampedMetaKey(k) {
			out[k] = v
		}
	}
	return out, nil
}
