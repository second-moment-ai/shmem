package cli

import (
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// importKeyMeta is the metadata key holding an importer's stable id for a
// record. It lives in metadata rather than the fact's dedup_key, which the
// sync layer reads as already queued for push.
const importKeyMeta = types.MetaImportKey

// sameTurnWindow bounds how far apart in time a stored fact and an
// imported fact can be and still be the same turn. A hook stamps a fact
// when it fires, which can trail the transcript's timestamp for the turn:
// PostToolUse fires only after the tool has run.
const sameTurnWindow = 10 * time.Minute

// importDedup decides which imported facts the store already holds.
//
// Three checks, any of which skips a fact:
//
//   - Same import key (metadata importKeyMeta) as a stored fact. Importers
//     whose records carry a stable id (a snapshot) set one, so a re-import
//     dedups even when a record's timestamp isn't stable.
//   - Same content and timestamp as a stored fact (dedupHash). This
//     catches re-running an import over unchanged sessions.
//   - A stored fact from the same session (metadata session_id), with the
//     same source, whose text is the imported text or starts with it as a
//     line, within sameTurnWindow. This catches turns the hooks captured
//     live: a hook stamps its own capture time, and appends to the text
//     the importer produces for the turn (a tool call's output, a short
//     prompt's reply context), so the hash never matches.
//
// Only live captures (facts without imported_from) take part in the second
// check. Each stands for one imported fact at most, so a real repeat
// (the same tool output from a rerun command) stays a separate event,
// and transcript content the hooks never stored (an assistant message
// between tool calls, a turn whose capture failed) still comes in.
type importDedup struct {
	keys     map[string]types.FactID
	hashes   map[uint64]types.FactID
	sessions map[string][]*storedTurn
	// ids holds every stored fact's id, and snapIDs maps a stored
	// snapshot fact's snapshot_id (full UUIDs only) to its id, so a
	// snapshot's parent link can name a fact loaded before this run.
	ids     map[types.FactID]bool
	snapIDs map[string]types.FactID
}

// storedTurn is a stored fact that an imported fact may duplicate.
type storedTurn struct {
	id      types.FactID
	content string
	source  types.Source
	ts      time.Time
	used    bool
}

func newImportDedup() *importDedup {
	return &importDedup{keys: map[string]types.FactID{}, hashes: map[uint64]types.FactID{}, sessions: map[string][]*storedTurn{},
		ids: map[types.FactID]bool{}, snapIDs: map[string]types.FactID{}}
}

// loadImportDedup seeds an importDedup from every fact in memDB.
func loadImportDedup(memDB *db.MemoryDB) (*importDedup, error) {
	existing, err := memDB.Store.All()
	if err != nil {
		return nil, err
	}
	d := newImportDedup()
	for _, f := range existing {
		d.ids[f.ID] = true
		// Only a snapshot import's own facts stand for a snapshot id: their
		// import_key, stamped like snapshot_id, says so. A snapshot_id some
		// other write left on a fact (a caller could set the key before it
		// was stamped, and facts never change) is ignored, so it cannot claim
		// a later page's parent or shadow the real one.
		if old := f.Metadata[types.MetaSnapshotID]; types.ValidFactID(old) && strings.HasPrefix(f.Metadata[importKeyMeta], snapshotImportKeyPrefix) {
			if _, dup := d.snapIDs[old]; !dup {
				d.snapIDs[old] = f.ID
			}
		}
		if k := f.Metadata[importKeyMeta]; k != "" {
			d.keys[k] = f.ID
		}
		d.hashes[dedupHash(f.Content, f.Timestamp)] = f.ID
		// Only live captures stand for turns. An earlier import's fact is
		// already caught by its hash; as a stored turn it would also absorb
		// a real repeat of itself in a later stretch of the session. Nor is
		// what sharing wrote from a session's turns (a redacted or edited
		// copy, a distillation) one of them.
		if sid := f.Metadata["session_id"]; sid != "" && f.Metadata["imported_from"] == "" &&
			f.Metadata["redacted_by"] == "" && f.Metadata["distilled_from"] == "" {
			d.sessions[sid] = append(d.sessions[sid], &storedTurn{id: f.ID, content: f.Content, source: f.Source, ts: f.Timestamp})
		}
	}
	return d, nil
}

// loadImportKeys seeds an importDedup from the stored import keys that
// start with prefix, and nothing else (see openKeyedImportSink).
func loadImportKeys(memDB *db.MemoryDB, prefix string) (*importDedup, error) {
	keys, err := memDB.Store.ImportKeys(prefix)
	if err != nil {
		return nil, err
	}
	d := newImportDedup()
	for k, id := range keys {
		d.keys[k] = id
	}
	return d, nil
}

// seen reports whether f is already in the store, or earlier in this
// import run, and records it as seen otherwise.
func (d *importDedup) seen(f types.Fact) bool {
	_, dup := d.match(f)
	return dup
}

// storedParent resolves a snapshot parent link that names no fact in the
// file being imported: a stored fact an earlier snapshot import loaded
// from that id, or a stored fact with that id (a snapshot loaded back into
// the store that exported it). Short ids are never matched, since they
// repeat across stores.
func (d *importDedup) storedParent(old string) (types.FactID, bool) {
	if !types.ValidFactID(old) {
		return "", false
	}
	if id, ok := d.snapIDs[old]; ok {
		return id, true
	}
	if d.ids[types.FactID(old)] {
		return types.FactID(old), true
	}
	return "", false
}

// match is seen that also returns the id of the fact f duplicates: the
// stored fact, or the earlier fact of this run that will be inserted. The
// key and hash are recorded against that id, never against a skipped
// fact's own id, which is never inserted, so a later duplicate is matched
// to a fact that exists.
func (d *importDedup) match(f types.Fact) (types.FactID, bool) {
	k := f.Metadata[importKeyMeta]
	if k != "" {
		if id, ok := d.keys[k]; ok {
			return id, true
		}
	}
	key := dedupHash(f.Content, f.Timestamp)
	id, dup := d.hashes[key]
	if !dup {
		if t := d.sameTurn(f); t != nil {
			t.used = true
			id, dup = t.id, true
		}
	}
	if !dup {
		id = f.ID
	}
	if k != "" {
		d.keys[k] = id
	}
	d.hashes[key] = id
	if dup {
		return id, true
	}
	return "", false
}

// sameTurn returns the unused stored fact that records the same turn as f,
// or nil: an exact text match before a line-prefix one, then the nearest
// in time.
func (d *importDedup) sameTurn(f types.Fact) *storedTurn {
	sid := f.Metadata["session_id"]
	if sid == "" || f.Content == "" {
		return nil
	}
	var best *storedTurn
	var bestGap time.Duration
	bestExact := false
	for _, t := range d.sessions[sid] {
		if t.used || t.source != f.Source {
			continue
		}
		exact := t.content == f.Content
		if !exact && !strings.HasPrefix(t.content, f.Content+"\n") {
			continue
		}
		gap := t.ts.Sub(f.Timestamp)
		if gap < 0 {
			gap = -gap
		}
		if gap > sameTurnWindow {
			continue
		}
		if best == nil || (exact && !bestExact) || (exact == bestExact && gap < bestGap) {
			best, bestGap, bestExact = t, gap, exact
		}
	}
	return best
}
