package staging

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A replay runs the share rules over memory written before the scan
// first saw it: history from before sharing was turned on, or before a
// rule change. Its range, from From up to the moment it was asked for,
// is cut into segments of about equal size, which ScanReplaySegment
// works through side by side, one window at a time, each by fact time
// with its own cursor. Facts written after the replay was asked for are
// the arrival cursor's. Dedup, discards and never-rules apply exactly as
// they do to new facts; segments are disjoint, so their windows never
// share a fact.
//
// One thing differs from a scan of new facts: a replay only nominates.
// A rule in share mode stages what it matches, aimed at its target, for
// the person to review, as a draft rule would. A history is weeks of
// work read in minutes, and shares placed at that rate reach a space's
// readers before anyone has looked at one. AutoShare, asked for by
// name, lets share-mode rules share as they do for new facts.
type ReplayState struct {
	From     time.Time       `json:"from"`  // asked to start here (zero: the earliest memory)
	Until    time.Time       `json:"until"` // when it was asked for; the end of history
	Segments []ReplaySegment `json:"segments"`
	// AutoShare lets share-mode rules share what this replay finds
	// without review. Off unless the replay was asked for with it.
	// Always written, so a client can tell a server that only nominates
	// from one too old to know the difference.
	AutoShare bool `json:"auto_share"`
}

// ReplaySegment is one stretch of a replay's history: facts after From
// and no later than Until.
type ReplaySegment struct {
	From    time.Time `json:"from"`
	Until   time.Time `json:"until"`
	Cursor  time.Time `json:"cursor"`            // facts after this are still to come
	Total   int       `json:"total"`             // facts in the segment when the replay started
	Facts   int       `json:"facts,omitempty"`   // facts read so far
	Windows int       `json:"windows,omitempty"` // windows evaluated so far
	Done    bool      `json:"done,omitempty"`
	// NominateOnly keeps this segment's matches in review even when the
	// replay shares (AutoShare): the user asked to share the history
	// they replayed, not a segment added to it later, such as one
	// FixReadNominations queues to re-nominate what it withdrew.
	NominateOnly bool `json:"nominate_only,omitempty"`
}

// Progress sums the segments: facts read of the total, and how many
// segments are finished.
func (r ReplayState) Progress() (facts, total, done int) {
	for _, s := range r.Segments {
		facts += s.Facts
		total += s.Total
		if s.Done {
			done++
		}
	}
	return facts, total, done
}

// Pending lists the segments not yet finished.
func (r ReplayState) Pending() []int {
	var out []int
	for i, s := range r.Segments {
		if !s.Done {
			out = append(out, i)
		}
	}
	return out
}

func replayPath(root string) string { return filepath.Join(root, "staging-replay.json") }

// Replay returns the active replay, or nil.
func Replay(root string) *ReplayState {
	replayMu.Lock()
	defer replayMu.Unlock()
	return readReplay(root)
}

// readReplay is Replay for a caller holding replayMu.
func readReplay(root string) *ReplayState {
	data, err := os.ReadFile(replayPath(root))
	if err != nil {
		return nil
	}
	var r ReplayState
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

// saveReplay replaces the replay file whole, by rename, so a reader in
// another process sees the old state or the new and never a file half
// written, which reads as no replay at all.
func saveReplay(root string, r ReplayState) error {
	data, _ := json.Marshal(r)
	path := replayPath(root)
	tmp, err := os.CreateTemp(root, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = whileShared(func() error { return renameReplay(tmp.Name(), path) })
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// renameReplay is os.Rename, for tests to fail.
var renameReplay = os.Rename

// On Windows a file another process has open can be neither replaced nor
// removed, and share_status in another process opens the replay file to
// read it. That read is over in a moment, so whileShared tries op again
// for up to replayShareWait before giving up.
const (
	replayShareWait  = 500 * time.Millisecond
	replaySharePause = 10 * time.Millisecond
)

func whileShared(op func() error) error {
	err := op()
	if runtime.GOOS != "windows" {
		return err
	}
	for waited := time.Duration(0); err != nil && waited < replayShareWait; waited += replaySharePause {
		time.Sleep(replaySharePause)
		err = op()
	}
	return err
}

// replayMu orders access to the replay file in this process: segments
// saving progress side by side, a new replay replacing one in flight,
// and every read. A worker that read the file mid-write would take its
// segment's replay for gone and leave the segment unfinished.
var replayMu sync.Mutex

// sameReplay reports whether a and b are the same request.
func sameReplay(a, b ReplayState) bool { return a.Until.Equal(b.Until) && a.From.Equal(b.From) }

// ErrReplayFuture is StartReplay's answer for a start at or after now.
var ErrReplayFuture = errors.New("a replay starts in the past: nothing has been written after now")

// StartReplay asks for the memory in dbPath written from since until now
// to be replayed, cut into at most parts segments of about equal size. A
// zero since starts at the earliest memory. It replaces a replay already
// running; a scan in flight with a window of the old one leaves the new
// one in place. The replay only nominates unless autoShare is set (see
// ReplayState).
func StartReplay(root, dbPath string, since time.Time, parts int, autoShare bool) (ReplayState, error) {
	now := time.Now().UTC()
	if !since.IsZero() && !since.Before(now) {
		return ReplayState{}, ErrReplayFuture
	}
	start := since.UTC()
	if start.IsZero() {
		// FactsSince compares instants with >, so the cursor sits just
		// before the earliest instant any fact could carry.
		start = time.Unix(0, 0).UTC()
	}
	stamps, err := factTimes(dbPath, start, now)
	if err != nil {
		return ReplayState{}, err
	}
	r := ReplayState{From: since.UTC(), Until: now, Segments: splitTimes(stamps, start, now, parts), AutoShare: autoShare}
	replayMu.Lock()
	defer replayMu.Unlock()
	return r, saveReplay(root, r)
}

// factTimes lists the timestamps of the facts after from and no later
// than until, oldest first.
func factTimes(dbPath string, from, until time.Time) ([]time.Time, error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	defer memDB.Close()
	facts, err := memDB.Store.FactsSince(from, 0, "")
	if err != nil {
		return nil, err
	}
	var out []time.Time
	for _, f := range facts {
		if f.Timestamp.After(until) {
			break
		}
		out = append(out, f.Timestamp)
	}
	return out, nil
}

// splitTimes cuts (from, until] into at most parts segments holding about
// equal numbers of the stamps, each cut falling between two instants.
func splitTimes(stamps []time.Time, from, until time.Time, parts int) []ReplaySegment {
	if parts < 1 {
		parts = 1
	}
	var segs []ReplaySegment
	lo, start := 0, from
	for p := 1; p < parts && lo < len(stamps); p++ {
		hi := len(stamps) * p / parts
		for hi < len(stamps) && hi > lo && sameInstant(stamps[hi-1], stamps[hi]) {
			hi++ // keep facts sharing an instant in one segment
		}
		if hi <= lo || hi >= len(stamps) {
			continue
		}
		end := stamps[hi-1]
		segs = append(segs, ReplaySegment{From: start, Until: end, Cursor: start, Total: hi - lo})
		lo, start = hi, end
	}
	return append(segs, ReplaySegment{From: start, Until: until, Cursor: start, Total: len(stamps) - lo})
}

// StopReplay ends a replay; nominations it made stay.
func StopReplay(root string) {
	replayMu.Lock()
	defer replayMu.Unlock()
	os.Remove(replayPath(root))
}

// ScanReplaySegment evaluates the next window of segment seg of the
// active replay, under the segment's own lock rather than the scan's,
// so segments run side by side and beside the arrival scans. The result
// carries the replay as it stands after the window (nil when there is
// none, or another replay replaced it); a finished segment has Done set.
// A segment already being scanned elsewhere returns an empty result.
func ScanReplaySegment(pub sharing.Publisher, l llm.LLM, seg int) (ScanResult, error) {
	res, err := scanWith(pub, l, time.Time{}, "", seg)
	if err == nil {
		// The window was evaluated but its progress not saved: an error,
		// so the caller backs off rather than read the window again at
		// once.
		err = res.replayErr
	}
	return res, err
}

// A replay window holds about one working session. The evaluator names
// at most a few moments per window, so a window spanning several
// sessions loses moments it would have named had they been read apart:
// on a sample of moments that 400-fact windows skipped, session-sized
// windows recovered 21 of 30 against 10 of 30. A window ends at the
// first gap of replaySessionGap between the user's facts once it holds
// replaySessionMin of them (so sparse history, a note here and there,
// is not one evaluation per fact), and at replaySessionCap. Scans of new
// facts are left alone; they arrive a session at a time.
const (
	replaySessionGap = 30 * time.Minute
	replaySessionMin = 20
	replaySessionCap = 60
)

// sessionFit returns how many of facts, in time order, the window
// takes. A window cut at the cap ends just before the latest typed
// request past replaySessionMin, so a request stays with the work it
// began (startAtAsk only finds it within the window). A cut never falls
// between facts sharing an instant: the cursor is exclusive and would
// step over the rest of them.
func sessionFit(facts []types.Fact) int {
	n := len(facts)
	if n <= replaySessionMin {
		return n
	}
	for i := replaySessionMin; i < n && i <= replaySessionCap; i++ {
		if facts[i].Timestamp.Sub(facts[i-1].Timestamp) >= replaySessionGap {
			return i
		}
	}
	if n <= replaySessionCap {
		return n
	}
	k := replaySessionCap
	for p := replaySessionCap; p > replaySessionMin; p-- {
		if isPrompt(facts[p]) {
			k = p
			break
		}
	}
	for c := k; c > 0; c-- {
		if !sameInstant(facts[c-1].Timestamp, facts[c].Timestamp) {
			return c
		}
	}
	for k < n && sameInstant(facts[k-1].Timestamp, facts[k].Timestamp) {
		k++ // every fact so far shares one instant: take the whole run
	}
	return k
}

// segmentWindow gathers segment s's next window: up to limit facts after
// its cursor and no later than its end, kept to the user's own activity,
// to one working session (sessionFit), and to what one evaluator prompt
// holds. through is where the cursor
// moves once the window is evaluated, and read how many facts that moves
// past; done says the segment is exhausted.
func segmentWindow(s ReplaySegment, dbPath string, limit int, project, selfUser string) (facts []types.Fact, through time.Time, read int, done bool, err error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, s.Cursor, 0, false, err
	}
	defer memDB.Close()
	raw, err := memDB.Store.FactsSince(s.Cursor, limit, project)
	if err != nil {
		return nil, s.Cursor, 0, false, err
	}
	n := 0
	for n < len(raw) && !raw[n].Timestamp.After(s.Until) {
		n++
	}
	if n == 0 {
		return nil, s.Cursor, 0, true, nil
	}
	raw = raw[:n]
	through, read = raw[n-1].Timestamp, n
	var own []int // raw index of each own fact
	for i, f := range raw {
		if isOwnActivity(f, selfUser) {
			facts = append(facts, f)
			own = append(own, i)
		}
	}
	if k := min(evaluatorFit(facts), sessionFit(facts)); k < len(facts) {
		// The rest lead the next window. The cursor is exclusive, so the
		// cut falls between two instants: facts sharing the instant of
		// the last one kept would otherwise be stepped over. (A window
		// whose every fact shares one instant is cut where it fits;
		// nothing else could make progress.)
		for c := k; c > 0; c-- {
			if !sameInstant(facts[c-1].Timestamp, facts[c].Timestamp) {
				k = c
				break
			}
		}
		facts = facts[:k]
		through, read = facts[k-1].Timestamp, own[k-1]+1
	}
	return facts, through, read, false, nil
}

// advanceSegment records a window of segment seg read through through
// (or, with done, the segment finished), and returns the replay as it
// then stands; nil if another replay has replaced r. The last segment to
// finish ends the replay. If the progress can't be saved, the error says
// so and the replay returned is the one still on disk, where the window
// is yet to be read.
func advanceSegment(root string, r ReplayState, seg int, through time.Time, read int, done bool) (*ReplayState, error) {
	replayMu.Lock()
	defer replayMu.Unlock()
	cur := readReplay(root)
	if cur == nil || !sameReplay(*cur, r) || seg >= len(cur.Segments) {
		return nil, nil
	}
	onDisk := *cur
	onDisk.Segments = append([]ReplaySegment(nil), cur.Segments...)
	s := &cur.Segments[seg]
	if done {
		s.Done = true
	} else {
		s.Cursor = through
		s.Facts += read
		s.Windows++
	}
	var err error
	if len(cur.Pending()) == 0 {
		err = whileShared(func() error {
			if err := os.Remove(replayPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		})
	} else {
		err = saveReplay(root, *cur)
	}
	if err != nil {
		return &onDisk, fmt.Errorf("saving replay progress: %w", err)
	}
	return cur, nil
}

// sameInstant reports whether the store's cursor comparison could tell a
// and b apart: it compares julianday() values, whose resolution is
// coarser than a millisecond.
func sameInstant(a, b time.Time) bool {
	d := a.Sub(b)
	return d < time.Millisecond && d > -time.Millisecond
}
