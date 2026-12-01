package staging

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A replay runs the share rules over memory written before the scan
// first saw it: history from before sharing was turned on, or before a
// rule change. It walks the store by fact time, one window per scan,
// from From up to the moment it was asked for; facts written after that
// are the arrival cursor's. It rides on ordinary scans: a scan with
// nothing newly arrived takes the replay's next window instead, and an
// active replay keeps the scan state's backlog flag set, so the server's
// sweeps work through it without the cooldown. Dedup, discards and
// never-rules apply exactly as they do to new facts.
type ReplayState struct {
	From    time.Time `json:"from"`              // asked to start here
	Until   time.Time `json:"until"`             // when it was asked for; the end of history
	Cursor  time.Time `json:"cursor"`            // facts after this are still to come
	Windows int       `json:"windows,omitempty"` // windows evaluated so far
	Facts   int       `json:"facts,omitempty"`   // facts evaluated so far
}

func replayPath(root string) string { return filepath.Join(root, "staging-replay.json") }

// Replay returns the active replay, or nil.
func Replay(root string) *ReplayState {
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

func saveReplay(root string, r ReplayState) error {
	data, _ := json.Marshal(r)
	return os.WriteFile(replayPath(root), data, 0600)
}

// ErrReplayFuture is StartReplay's answer for a start at or after now.
var ErrReplayFuture = errors.New("a replay starts in the past: nothing has been written after now")

// StartReplay asks the scans to work through memory written from since
// until now. A zero since starts at the earliest memory. It replaces a
// replay already running; a scan in flight with a window of the old one
// leaves the new one in place (see advanceReplay).
func StartReplay(root string, since time.Time) (ReplayState, error) {
	now := time.Now().UTC()
	if !since.IsZero() && !since.Before(now) {
		return ReplayState{}, ErrReplayFuture
	}
	r := ReplayState{From: since.UTC(), Until: now, Cursor: since.UTC()}
	if r.Cursor.IsZero() {
		// FactsSince compares instants with >, so the cursor sits just
		// before the earliest instant any fact could carry.
		r.Cursor = time.Unix(0, 0).UTC()
	}
	replayMu.Lock()
	defer replayMu.Unlock()
	return r, saveReplay(root, r)
}

// replayMu orders the replay file's read-modify-writes in this process:
// a scan advancing its replay against a new one being started.
var replayMu sync.Mutex

// sameReplay reports whether a and b are the same request.
func sameReplay(a, b ReplayState) bool { return a.Until.Equal(b.Until) && a.From.Equal(b.From) }

// advanceReplay saves r's progress unless another replay has replaced it.
func advanceReplay(root string, r ReplayState) {
	replayMu.Lock()
	defer replayMu.Unlock()
	if cur := Replay(root); cur != nil && sameReplay(*cur, r) {
		saveReplay(root, r)
	}
}

// endReplay removes r once it has reached its end, unless another replay
// has replaced it.
func endReplay(root string, r ReplayState) {
	replayMu.Lock()
	defer replayMu.Unlock()
	if cur := Replay(root); cur != nil && sameReplay(*cur, r) {
		os.Remove(replayPath(root))
	}
}

// StopReplay ends a replay; nominations it made stay.
func StopReplay(root string) {
	replayMu.Lock()
	defer replayMu.Unlock()
	os.Remove(replayPath(root))
}

// replayWindow gathers the replay's next window: up to limit facts
// after the cursor and no later than Until, kept to the user's own
// activity and to what one evaluator prompt holds. through is where the
// cursor moves once the window is evaluated; done says history is
// exhausted (the window is then empty).
func replayWindow(r ReplayState, dbPath string, limit int, project, selfUser string) (facts []types.Fact, through time.Time, done bool, err error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, r.Cursor, false, err
	}
	defer memDB.Close()
	raw, err := memDB.Store.FactsSince(r.Cursor, limit, project)
	if err != nil {
		return nil, r.Cursor, false, err
	}
	// Facts after Until arrived after the replay was asked for: the
	// arrival cursor scans them.
	n := 0
	for n < len(raw) && !raw[n].Timestamp.After(r.Until) {
		n++
	}
	if n == 0 {
		return nil, r.Cursor, true, nil
	}
	raw = raw[:n]
	through = raw[n-1].Timestamp
	facts = ownActivity(raw, selfUser)
	if k := evaluatorFit(facts); k < len(facts) {
		// The rest lead the next window. The cursor is exclusive, so the
		// cut falls between two instants: facts sharing the instant of
		// the last one kept would otherwise be stepped over.
		// (A window whose every fact shares one instant is cut where it
		// fits; nothing else could make progress.)
		for c := k; c > 0; c-- {
			if !sameInstant(facts[c-1].Timestamp, facts[c].Timestamp) {
				k = c
				break
			}
		}
		facts = facts[:k]
		through = facts[k-1].Timestamp
	}
	return facts, through, false, nil
}

// sameInstant reports whether the store's cursor comparison could tell a
// and b apart: it compares julianday() values, whose resolution is
// coarser than a millisecond.
func sameInstant(a, b time.Time) bool {
	d := a.Sub(b)
	return d < time.Millisecond && d > -time.Millisecond
}
