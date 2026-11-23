package cli

import (
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// liveCaptureSlack widens a session's live-captured span backwards. A
// hook stamps a fact when it fires, which can trail the transcript's own
// timestamp for the same turn: PostToolUse fires only after the tool has
// run. Without the slack, the turn that preceded the first live capture
// would be imported a second time.
const liveCaptureSlack = time.Minute

// importDedup decides which imported facts the store already holds.
//
// Two checks, either of which skips a fact:
//
//   - Same content and timestamp as a stored fact (dedupHash). This
//     catches re-running an import over unchanged sessions.
//   - A timestamp inside the span the store already covers for the
//     fact's session (metadata session_id). A hook captures a turn with
//     different text and time than an import of the same turn produces
//     (the tool fact carries the tool's output; the timestamp is the
//     capture time, not the transcript's), so the hash cannot match.
//     Matching on session and time instead skips every turn the hooks,
//     or an earlier import, already saved, while turns from before the
//     hooks were installed, or after they stopped, still come in.
//
// Matching on text alone would also drop real repeats (the same tool
// output from a rerun command), which are separate events.
type importDedup struct {
	hashes   map[uint64]bool
	sessions map[string]sessionSpan
}

// sessionSpan is the period of a session the store already holds.
type sessionSpan struct{ from, through time.Time }

func newImportDedup() *importDedup {
	return &importDedup{hashes: map[uint64]bool{}, sessions: map[string]sessionSpan{}}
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
		sid := f.Metadata["session_id"]
		if sid == "" || f.Timestamp.IsZero() {
			continue
		}
		from := f.Timestamp
		if f.Metadata["imported_from"] == "" {
			from = from.Add(-liveCaptureSlack)
		}
		span, ok := d.sessions[sid]
		if !ok {
			d.sessions[sid] = sessionSpan{from: from, through: f.Timestamp}
			continue
		}
		if from.Before(span.from) {
			span.from = from
		}
		if f.Timestamp.After(span.through) {
			span.through = f.Timestamp
		}
		d.sessions[sid] = span
	}
	return d, nil
}

// seen reports whether f is already in the store, or earlier in this
// import run, and records it as seen otherwise. Only facts present when
// the importDedup was loaded define session spans, so the facts of one
// run never shadow each other.
func (d *importDedup) seen(f types.Fact) bool {
	if span, ok := d.sessions[f.Metadata["session_id"]]; ok &&
		!f.Timestamp.Before(span.from) && !f.Timestamp.After(span.through) {
		return true
	}
	key := dedupHash(f.Content, f.Timestamp)
	if d.hashes[key] {
		return true
	}
	d.hashes[key] = true
	return false
}
