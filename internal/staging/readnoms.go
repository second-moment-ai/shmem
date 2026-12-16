package staging

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Reads (an agent asking shmem for memory, see package readfact) are
// never shared, and a scan no longer nominates them. Nominations staged
// before that can still hold them, and sharing one would be refused
// whole (sharing.ErrReadNotShareable). FixReadNominations takes the
// reads out of those nominations, once per staging store.

// readNominationsPass names FixReadNominations in the passes table.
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
	// Withdrawn are redacted or narrated nominations, forgotten with
	// the facts minted for them: their text was written from the reads
	// and may quote them.
	Withdrawn []string `json:"withdrawn,omitempty"`
	// Renominate is how many stretches of history were queued for a
	// replay to nominate again, without the reads.
	Renominate int `json:"renominate,omitempty"`
	// Warning is Forget's, when facts minted for a withdrawn nomination
	// could not be deleted.
	Warning string `json:"warning,omitempty"`
}

// Changed reports whether the pass changed any nomination.
func (f ReadNominationFix) Changed() bool {
	return len(f.Trimmed)+len(f.Discarded)+len(f.Merged)+len(f.Withdrawn) > 0
}

// discardedReadsNote is the note on a nomination discarded because it
// held nothing but reads.
const discardedReadsNote = "discarded: it held only reads (an agent asking shmem for memory), which are never shared"

// FixReadNominations takes the reads out of the nominations awaiting
// review in pub's staging, once: the pass is recorded as done in
// staging.db and does nothing after that. A fact is a read when its
// metadata says so or its content records one
// (readfact.IsReadCapture). It runs only once the store has labelled
// older reads (store.ReadLabelsPending), so that sharing, which trusts
// the label alone, agrees with it. A source fact missing from the store
// is left where it is.
//
//   - A nomination shipping its span as is loses the reads from its
//     span; one that held only reads is discarded with a note, and one
//     whose remaining span another nomination for the same target
//     already holds is removed, as Forget would.
//   - A redacted or narrated nomination ships text written from its
//     span, reads included, which may quote them. It is forgotten
//     (Forget: its row goes, and the facts minted for it are deleted
//     unless something else uses them), and the stretch of history its
//     other facts span is queued for a replay, which nominates the
//     moment again from the facts alone. The replay needs a model, so
//     it runs where replays run, not here.
//
// Nominations shared or discarded are left alone. Sharing still refuses
// any read, whatever this pass missed. The pass takes the scan lock, so
// it never runs beside a scan; while one runs it does nothing and
// reports Done false, for the caller to try again later.
func FixReadNominations(pub sharing.Publisher) (ReadNominationFix, error) {
	var fix ReadNominationFix
	root := pub.Root
	if _, err := os.Stat(Path(root)); err != nil {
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
	// The replay this pass queues re-nominates the spans it withdraws,
	// and the scan knows a read by its label alone: until the store has
	// labelled every earlier read, a replay could nominate one again.
	if pending, err := labelsPending(pub.DBPath); err != nil || pending {
		return fix, err
	}
	release := tryScanLock(root)
	if release == nil {
		return fix, nil // a scan is running: try again after it
	}
	defer release()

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
		return ok && (readfact.IsRead(f.Metadata) || readfact.IsReadCapture(f.Content))
	}

	var withdraw []string
	var spans []timeSpan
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
			withdraw = append(withdraw, it.ID)
			if s, ok := spanOf(rest, facts); ok {
				spans = append(spans, s)
			}
			continue
		}
		if len(rest) == 0 {
			if err := ib.SetStatus(it.ID, StatusDiscarded, it.DistilledID); err != nil {
				return fix, err
			}
			if err := ib.SetNote(it.ID, discardedReadsNote); err != nil {
				return fix, err
			}
			fix.Discarded = append(fix.Discarded, it.ID)
			continue
		}
		switch err := ib.UpdateSpan(it.ID, rest); {
		case err == nil:
			fix.Trimmed = append(fix.Trimmed, it.ID)
		case strings.Contains(err.Error(), "UNIQUE constraint failed"):
			// Another nomination for this target is already this span:
			// it stands for the moment. Removed, not discarded, since a
			// discard would keep the facts from ever being nominated.
			if err := ib.Remove([]string{it.ID}); err != nil {
				return fix, err
			}
			fix.Merged = append(fix.Merged, it.ID)
		default:
			return fix, err
		}
	}

	if len(withdraw) > 0 {
		// Queued before the nominations go, so a failure between the
		// two leaves them to be found by the next run, not lost.
		n, err := queueRenomination(root, pub.DBPath, spans)
		if err != nil {
			return fix, fmt.Errorf("queue the withdrawn nominations' facts for a replay: %w", err)
		}
		fix.Renominate = n
		res, err := Forget(pub, ForgetRequest{IDs: withdraw})
		if err != nil {
			return fix, err
		}
		// The nominations are gone either way; a minted fact left
		// behind is clutter in the user's own store, not a share.
		fix.Warning = res.Warning
		fix.Withdrawn = withdraw
	}

	if err := ib.markPassDone(readNominationsPass); err != nil {
		return fix, err
	}
	fix.Done = true
	return fix, nil
}

// labelsPending is readLabelsPending; a test replaces it to stand in for
// a backfill that an open could not finish.
var labelsPending = readLabelsPending

// readLabelsPending reports whether the store at dbPath has yet to label
// every earlier read (store.ReadLabelsPending). Opening it runs the
// backfill, so this is false unless that open could not finish it.
func readLabelsPending(dbPath string) (bool, error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return false, err
	}
	defer memDB.Close()
	return memDB.Store.ReadLabelsPending()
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

// timeSpan is a stretch of history, as a replay segment reads it: the
// facts after From and no later than Until.
type timeSpan struct{ From, Until time.Time }

// spanOf is the stretch of history the facts ids name span, from just
// before the earliest: a replay's cursor is exclusive and tells apart
// instants only to about a millisecond (see sameInstant). ok is false
// when the store holds none of them.
func spanOf(ids []string, facts map[string]types.Fact) (timeSpan, bool) {
	var s timeSpan
	ok := false
	for _, id := range ids {
		f, found := facts[id]
		if !found {
			continue
		}
		ts := f.Timestamp.UTC()
		if !ok || ts.Before(s.From) {
			s.From = ts
		}
		if !ok || ts.After(s.Until) {
			s.Until = ts
		}
		ok = true
	}
	s.From = s.From.Add(-time.Second)
	return s, ok
}

// queueRenomination has a replay read spans again, so a scan nominates
// what they hold afresh. Spans that overlap are read as one. A replay
// already under way keeps its range and progress and gains the spans
// as segments of its own, unless a segment of it still to be read
// covers one; with none, a replay of just the spans starts. Like any
// replay it only nominates. It returns how many segments it added.
func queueRenomination(root, dbPath string, spans []timeSpan) (int, error) {
	spans = mergeSpans(spans)
	if len(spans) == 0 {
		return 0, nil
	}
	// One read of the store covers every span (they are merged and in
	// order), rather than one read from each span's start.
	stamps, err := factTimes(dbPath, spans[0].From, spans[len(spans)-1].Until)
	if err != nil {
		return 0, err
	}
	segs := make([]ReplaySegment, 0, len(spans))
	for _, s := range spans {
		n := 0
		for _, t := range stamps {
			if t.After(s.From) && !t.After(s.Until) {
				n++
			}
		}
		// Nominate only, whatever replay it joins: what it withdrew was
		// waiting for review, and goes back to review.
		segs = append(segs, ReplaySegment{From: s.From, Until: s.Until, Cursor: s.From, Total: n, NominateOnly: true})
	}

	replayMu.Lock()
	defer replayMu.Unlock()
	cur := readReplay(root)
	if cur == nil {
		r := ReplayState{From: segs[0].From, Until: segs[len(segs)-1].Until, Segments: segs}
		return len(segs), saveReplay(root, r)
	}
	added := 0
	for _, seg := range segs {
		// A segment still to scan covers the span only if it, too, keeps
		// what it finds in review: one of a sharing replay would share the
		// moment this pass withdrew from review.
		covered := slices.ContainsFunc(cur.Segments, func(s ReplaySegment) bool {
			return !s.Done && (s.NominateOnly || !cur.AutoShare) &&
				!s.Cursor.After(seg.From) && !s.Until.Before(seg.Until)
		})
		if !covered {
			cur.Segments = append(cur.Segments, seg)
			added++
		}
	}
	if added == 0 {
		return 0, nil
	}
	return added, saveReplay(root, *cur)
}

// mergeSpans sorts spans and joins those that overlap.
func mergeSpans(spans []timeSpan) []timeSpan {
	sort.Slice(spans, func(i, j int) bool { return spans[i].From.Before(spans[j].From) })
	var out []timeSpan
	for _, s := range spans {
		if n := len(out); n > 0 && !s.From.After(out[n-1].Until) {
			if s.Until.After(out[n-1].Until) {
				out[n-1].Until = s.Until
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// passDone reports whether the one-time pass name has finished here.
func (d *DB) passDone(name string) (bool, error) {
	var done string
	err := d.db.QueryRow(`SELECT done FROM passes WHERE name = ?`, name).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// markPassDone records the one-time pass name as finished.
func (d *DB) markPassDone(name string) error {
	_, err := d.db.Exec(`INSERT OR IGNORE INTO passes (name, done) VALUES (?, ?)`, name, nowStamp())
	return err
}
