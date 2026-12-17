package staging

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Reads (an agent asking shmem for memory, see package readfact) are
// never shared, and a scan no longer nominates them. Nominations staged
// before that can still hold them, and sharing one would be refused
// whole (sharing.ErrReadNotShareable). FixReadNominations takes the
// reads out of those nominations, once per staging store.

// readNominationsPass names FixReadNominations in the staging_passes table.
const readNominationsPass = "read-nominations"

// ReadNominationFix reports what FixReadNominations did, by nomination
// id.
type ReadNominationFix struct {
	// Done is set once the pass has finished, now or on an earlier
	// run; a pass that could not run (a scan held the lock) or failed
	// leaves it unset, to run again.
	Done bool `json:"done"`
	// Trimmed are nominations shipping their span as is, with the reads
	// taken out of it.
	Trimmed []string `json:"trimmed,omitempty"`
	// Discarded are nominations of reads alone.
	Discarded []string `json:"discarded,omitempty"`
	// Merged are nominations that, without their reads, were the span of
	// another nomination for the same target, and were removed.
	Merged []string `json:"merged,omitempty"`
	// Rewrite are redacted or narrated nominations whose text, written
	// from the reads too, was deleted: they stay in review, shipping
	// nothing, until a scan writes it again from the rest of their span
	// (Item.NeedsRewrite).
	Rewrite []string `json:"rewrite,omitempty"`
	// Warning is set when text written for those nominations could not
	// be deleted: it stays in the user's own store, shared by nothing.
	Warning string `json:"warning,omitempty"`
}

// Changed reports whether the pass changed any nomination.
func (f ReadNominationFix) Changed() bool {
	return len(f.Trimmed)+len(f.Discarded)+len(f.Merged)+len(f.Rewrite) > 0
}

// discardedReadsNote is the note on a nomination discarded because it
// held nothing but reads.
const discardedReadsNote = "discarded: it held only reads (an agent asking shmem for memory), which are never shared"

// rewriteNote is the note on a nomination waiting for a scan to write
// its text again without the reads.
const rewriteNote = "being rewritten without reads (an agent asking shmem for memory), which are never shared: the next scan writes it again; until then it cannot be shared"

// FixReadNominations takes the reads out of the nominations awaiting
// review in pub's staging, once: the pass is recorded as done in
// staging.db and does nothing after that. A fact is a read when the
// store labels it one or would at the write (readfact.IsReadFact): the
// label, or a read capture's content with no kind of its own, so the pass
// need not wait for the store to label older reads, and agrees with the
// scan and with sharing, which read the label, about a fact whose kind a
// caller set. A source fact missing from the store is left where it is.
//
//   - A nomination shipping its span as is loses the reads from its
//     span; one that held only reads is discarded with a note, and one
//     whose remaining span another nomination for the same target
//     already holds is removed, as Forget would.
//   - A redacted or narrated nomination ships text written from its
//     span, reads included, which may quote them. It loses the reads
//     from its span and that text, which is deleted unless something
//     else uses it, and keeps its form, rule and target. It stays in
//     review but ships nothing (Item.NeedsRewrite) until the next scan
//     writes its text again from the rest of its span (rewritePending):
//     writing it needs a model, which this pass has not.
//
// Nominations shared or discarded are left alone. Sharing still refuses
// any read, whatever this pass missed. The pass takes the scan lock and
// the lock of every segment of a replay under way, so it never runs
// beside a scan; while one runs it does nothing and reports Done false,
// for the caller to try again later.
func FixReadNominations(pub sharing.Publisher) (ReadNominationFix, error) {
	var fix ReadNominationFix
	root := pub.Root
	if !Exists(projects.LocationOf(root)) {
		// No staging: nothing was ever nominated here, and nothing that
		// is nominated from now on holds a read.
		fix.Done = true
		return fix, nil
	}
	ib, err := Open(root)
	if err != nil {
		return fix, err
	}
	defer ib.Close()
	if done, err := ib.passDone(readNominationsPass); err != nil || done {
		fix.Done = done
		return fix, err
	}
	release := tryScanLock(root)
	if release == nil {
		return fix, nil // a scan is running: try again after it
	}
	defer release()
	replay := Replay(root)
	releaseSegs := lockReplaySegments(root, replay)
	if releaseSegs == nil {
		return fix, nil // a replay segment is being scanned: likewise
	}
	defer releaseSegs()

	pending, err := ib.List(StatusStaged)
	if err != nil {
		return fix, err
	}
	facts, err := factsByID(pub.DBPath, pending)
	if err != nil {
		return fix, err
	}
	isRead := func(id string) bool {
		f, ok := facts[id]
		return ok && readfact.IsReadFact(f.Metadata, f.Content)
	}

	var stale []string // text written for nominations from their reads
	for _, it := range pending {
		var reads, rest []string
		for _, id := range it.SourceIDs {
			if isRead(id) {
				reads = append(reads, id)
			} else {
				rest = append(rest, id)
			}
		}
		if len(reads) == 0 {
			continue
		}
		if it.Minted() {
			stale = append(stale, standIns(it)...)
			if it.DistilledID != "" {
				stale = append(stale, it.DistilledID)
			}
		}
		if len(rest) == 0 {
			if it.Minted() {
				// Its text goes with the reads it was written from.
				it.ShipIDs, it.DistilledID = nil, ""
				if err := ib.UpdateSpanDistilled(it); err != nil {
					return fix, err
				}
			}
			if err := ib.SetStatus(it.ID, StatusDiscarded, ""); err != nil {
				return fix, err
			}
			if err := ib.SetNote(it.ID, discardedReadsNote); err != nil {
				return fix, err
			}
			fix.Discarded = append(fix.Discarded, it.ID)
			continue
		}
		var uerr error
		if it.Minted() {
			next := it
			next.SourceIDs, next.ShipIDs, next.DistilledID = rest, nil, ""
			if next.Form == "" {
				next.Form = FormNarrate // an older nomination's one distilled fact
			}
			if uerr = ib.UpdateSpanDistilled(next); uerr == nil {
				if err := ib.SetNote(it.ID, rewriteNote); err != nil {
					return fix, err
				}
				fix.Rewrite = append(fix.Rewrite, it.ID)
			}
		} else if uerr = ib.UpdateSpan(it.ID, rest); uerr == nil {
			fix.Trimmed = append(fix.Trimmed, it.ID)
		}
		switch {
		case uerr == nil:
		case strings.Contains(uerr.Error(), "UNIQUE constraint failed"):
			// Another nomination for this target is already this span:
			// it stands for the moment. Removed, not discarded, since a
			// discard would keep the facts from ever being nominated.
			if err := ib.Remove([]string{it.ID}); err != nil {
				return fix, err
			}
			fix.Merged = append(fix.Merged, it.ID)
		default:
			return fix, uerr
		}
	}

	if len(stale) > 0 {
		fix.Warning = deleteStale(pub, ib, stale)
	}
	// A replay started meanwhile was not locked out: one of its segments
	// may have merged into a nomination from before the pass. Run again.
	if !sameReplayState(replay, Replay(root)) {
		return fix, nil
	}
	if err := ib.markPassDone(readNominationsPass); err != nil {
		return fix, err
	}
	fix.Done = true
	return fix, nil
}

// deleteStale deletes the facts written for nominations from their
// reads, as Forget deletes a forgotten nomination's: unless a nomination
// still names one or a share placed it somewhere. It returns a warning
// when some could not be deleted.
func deleteStale(pub sharing.Publisher, ib *DB, stale []string) string {
	items, err := ib.List("")
	if err != nil {
		return fmt.Sprintf("the text written from reads for %d nominations was kept: %v", len(stale), err)
	}
	held := map[string]bool{}
	for _, it := range items {
		for _, id := range it.SourceIDs {
			held[id] = true
		}
		for _, id := range it.ShipIDs {
			held[id] = true
		}
		held[it.DistilledID], held[it.PlacedID] = true, true
	}
	var free []string
	seen := map[string]bool{}
	for _, id := range stale {
		if id != "" && !held[id] && !seen[id] {
			seen[id] = true
			free = append(free, id)
		}
	}
	if _, _, err := pub.DeleteUnshared(free); err != nil {
		return fmt.Sprintf("some of the %d facts written from reads for nominations could not be deleted: %v", len(free), err)
	}
	return ""
}

// lockReplaySegments takes the lock of every unfinished segment of r,
// the replay under way, so no segment is scanned meanwhile, and returns
// what releases them; nil, holding none, when one is taken already.
func lockReplaySegments(root string, r *ReplayState) func() {
	var held []func()
	release := func() {
		for _, f := range held {
			f()
		}
	}
	if r == nil {
		return release
	}
	for i, s := range r.Segments {
		if s.Done {
			continue
		}
		f := trySegmentLock(root, i)
		if f == nil {
			release()
			return nil
		}
		held = append(held, f)
	}
	return release
}

// sameReplayState reports whether a and b are the same replay, or both
// none: StartReplay replaces one with another of a new range.
func sameReplayState(a, b *ReplayState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameReplay(*a, *b) && len(a.Segments) == len(b.Segments)
}

// RefuseReadNomination refuses sharing nomination id while its span holds
// a read and it ships text written from that span: the text may quote
// the read and carries no read label, so sharing would not refuse it.
// FixReadNominations takes the reads out of such a nomination and has
// its text written again; this holds whatever has not been through it
// yet (one imported, or returned to review after an unshare).
func RefuseReadNomination(pub sharing.Publisher, id string) error {
	ib, err := Open(pub.Root)
	if err != nil {
		return err
	}
	defer ib.Close()
	it, err := ib.Get(id)
	if err != nil || !it.Minted() {
		return err
	}
	facts, err := factsByID(pub.DBPath, []Item{it})
	if err != nil {
		return err
	}
	for _, f := range facts {
		if readfact.IsReadFact(f.Metadata, f.Content) {
			return mark(ErrNotStaged, "%s was written in part from reads (an agent asking shmem for memory), which are never shared; it can be shared once it is rewritten without them", id)
		}
	}
	return nil
}

// factsByID loads the source facts of items from the store at dbPath,
// by id; an id the store doesn't hold is absent.
func factsByID(dbPath string, items []Item) (map[string]types.Fact, error) {
	var ids []types.FactID
	seen := map[string]bool{}
	for _, it := range items {
		for _, id := range it.SourceIDs {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, types.FactID(id))
			}
		}
	}
	out := make(map[string]types.Fact, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	defer memDB.Close()
	facts, err := memDB.Store.GetMany(ids)
	if err != nil {
		return nil, err
	}
	for _, f := range facts {
		out[string(f.ID)] = f
	}
	return out, nil
}

// passDone reports whether the one-time pass name has finished here.
func (d *DB) passDone(name string) (bool, error) {
	var done string
	err := d.db.QueryRow(`SELECT done FROM staging_passes WHERE name = ?`, name).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// reopenReadsPass has FixReadNominations run again: nominations came into
// review that it has not seen.
func (d *DB) reopenReadsPass() error {
	_, err := d.db.Exec(`DELETE FROM staging_passes WHERE name = ?`, readNominationsPass)
	return err
}

// markPassDone records the one-time pass name as finished.
func (d *DB) markPassDone(name string) error {
	_, err := d.db.Exec(`INSERT OR IGNORE INTO staging_passes (name, done) VALUES (?, ?)`, name, nowStamp())
	return err
}
