package cli

import (
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sameTurnWindow bounds how far apart in time a stored fact and an
// imported fact can be and still be the same turn. A hook stamps a fact
// when it fires, which can trail the transcript's timestamp for the turn:
// PostToolUse fires only after the tool has run.
const sameTurnWindow = 10 * time.Minute

// importDedup decides which imported facts the store already holds.
//
// Two checks, either of which skips a fact:
//
//   - Same content and timestamp as a stored fact (dedupHash). This
//     catches re-running an import over unchanged sessions.
//   - A stored fact from the same session (metadata session_id), with the
//     same source, whose text is the imported text or starts with it as a
//     line, within sameTurnWindow. This catches turns the hooks captured
//     live: a hook stamps its own capture time, and appends to the text
//     the importer produces for the turn (a tool call's output, a short
//     prompt's reply context), so the hash never matches.
//
// Each stored fact stands for one imported fact at most, so a real repeat
// (the same tool output from a rerun command) stays a separate event,
// and transcript content the hooks never stored (an assistant message
// between tool calls, a turn whose capture failed) still comes in.
type importDedup struct {
	hashes   map[uint64]bool
	sessions map[string][]*storedTurn
}

// storedTurn is a stored fact that an imported fact may duplicate.
type storedTurn struct {
	content string
	source  types.Source
	ts      time.Time
	used    bool
}

func newImportDedup() *importDedup {
	return &importDedup{hashes: map[uint64]bool{}, sessions: map[string][]*storedTurn{}}
}

// loadImportDedup seeds an importDedup from every fact in memDB.
func loadImportDedup(memDB *db.MemoryDB) (*importDedup, error) {
	existing, err := memDB.Store.All()
	if err != nil {
		return nil, err
	}
	d := newImportDedup()
	for _, f := range existing {
		d.hashes[dedupHash(f.Content, f.Timestamp)] = true
		if sid := f.Metadata["session_id"]; sid != "" {
			d.sessions[sid] = append(d.sessions[sid], &storedTurn{content: f.Content, source: f.Source, ts: f.Timestamp})
		}
	}
	return d, nil
}

// seen reports whether f is already in the store, or earlier in this
// import run, and records it as seen otherwise.
func (d *importDedup) seen(f types.Fact) bool {
	key := dedupHash(f.Content, f.Timestamp)
	if d.hashes[key] {
		return true
	}
	if t := d.sameTurn(f); t != nil {
		t.used = true
		return true
	}
	d.hashes[key] = true
	return false
}

// sameTurn returns the unused stored fact nearest in time that records the
// same turn as f, or nil.
func (d *importDedup) sameTurn(f types.Fact) *storedTurn {
	sid := f.Metadata["session_id"]
	if sid == "" || f.Content == "" {
		return nil
	}
	var best *storedTurn
	var bestGap time.Duration
	for _, t := range d.sessions[sid] {
		if t.used || t.source != f.Source {
			continue
		}
		if t.content != f.Content && !strings.HasPrefix(t.content, f.Content+"\n") {
			continue
		}
		gap := t.ts.Sub(f.Timestamp)
		if gap < 0 {
			gap = -gap
		}
		if gap > sameTurnWindow {
			continue
		}
		if best == nil || gap < bestGap {
			best, bestGap = t, gap
		}
	}
	return best
}
