package staging

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// GatherFacts pulls facts for evaluation and distillation windows,
// excluding derived kinds (share-events, distillation outputs), reads
// (readfact.Shareable), and foreign-authored replicas — the window is
// about selfUser's own
// session activity, never a teammate's shares. selfUser may be the
// author stamp or the account: on the server it is the account, and a
// fact pushed from one of the account's devices carries a
// device-qualified stamp with the account as its owner.
func GatherFacts(dbPath string, since time.Time, limit int, project, selfUser string) ([]types.Fact, error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	defer memDB.Close()
	facts, err := memDB.Store.FactsSince(since, limit, project)
	if err != nil {
		return nil, err
	}
	return ownActivity(facts, selfUser), nil
}

// ownActivity keeps the facts that are selfUser's own session activity.
func ownActivity(facts []types.Fact, selfUser string) []types.Fact {
	out := facts[:0]
	for _, f := range facts {
		if isOwnActivity(f, selfUser) {
			out = append(out, f)
		}
	}
	return out
}

// isOwnActivity reports whether f is selfUser's own session activity.
func isOwnActivity(f types.Fact, selfUser string) bool {
	if f.Metadata["kind"] == "share-event" {
		return false
	}
	if !readfact.Shareable(f.Metadata) || readfact.IsReadCapture(f.Content) {
		// A read is never nominated or distilled for sharing. The content
		// check finds a read captured without the label (a replay reads
		// history).
		return false
	}
	if f.Metadata["distilled_from"] != "" || f.Metadata["redacted_by"] != "" {
		return false // pipeline outputs (and share stand-ins), not session activity
	}
	if f.Metadata["via"] != "" {
		// Replicated bytes (sweep/pull/wire) are never this user's
		// own session activity — and the marker is local trust
		// state, so a spoofed author field can't smuggle foreign
		// content into the nomination window.
		return false
	}
	if selfUser != "" && f.CallerUser != "" && f.CallerUser != selfUser && f.OwnerUser != selfUser {
		return false // a teammate's replica, not this user's work
	}
	return true
}

// lateGrace is how long before the last scan a fact may be stamped and
// still be evaluated, when it arrives after that scan: facts captured
// offline reach the store (a server, above all) when their client next
// connects. Older arrivals, such as a history import or a new client's
// first push of its backlog, are left out: they are not new work.
const lateGrace = 7 * 24 * time.Hour

// gatherWindow is the next scan's facts, by arrival: what the store
// received since the last scan, stamped no earlier than the floor (24h
// back on a first scan, lateGrace before the last scan after that).
// The window ends at the last fact the evaluator's prompt holds
// (evaluatorFit), so a fact is never stepped past unseen. next is the
// state to record once the window has been evaluated; its Backlog says
// facts are waiting past it.
func gatherWindow(root, dbPath string, limit int, project, selfUser string) (facts []types.Fact, next refreshState, err error) {
	st := loadScanState(root)
	now := time.Now()
	floor := now.Add(-24 * time.Hour)
	switch {
	case !st.LastEval.IsZero() && !st.ByArrival:
		// A state from before the arrival cursor: resume by fact time,
		// as that state was written, then record the cursor.
		floor = st.LastEval
	case st.Backlog && !st.Floor.IsZero():
		floor = st.Floor // still draining: keep the floor it started with
	case !st.LastEval.IsZero():
		floor = st.LastEval.Add(-lateGrace)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, st, err
	}
	defer memDB.Close()
	// Rows received since the last scan are read too: a fact can take a
	// rowid at or below the cursor when the store's newest row was
	// deleted first, and the scan's dedup absorbs a re-read.
	var receivedSince time.Time
	if st.ByArrival {
		receivedSince = st.LastEval
	}
	raw, seqs, seq, err := memDB.Store.FactsReceivedAfter(st.Seq, st.ReReadAfter, receivedSince, floor, limit, project)
	if err != nil {
		return nil, st, err
	}
	next = refreshState{LastEval: now, Seq: seq, ByArrival: true, Backlog: limit > 0 && len(raw) >= limit}
	var own []int64
	for i, f := range raw {
		if isOwnActivity(f, selfUser) {
			facts = append(facts, f)
			own = append(own, seqs[i])
		}
	}
	if n := evaluatorFit(facts); n < len(facts) {
		// The rest lead the next window.
		facts = facts[:n]
		next.Backlog = true
		if cut := own[n-1]; cut > st.Seq {
			next.Seq = cut
		} else {
			// Cut among rows read again for their receipt time (reused
			// rowids, below the cursor): keep the cursor and the receipt
			// time, and resume those rows past the cut.
			next.Seq, next.LastEval, next.ReReadAfter = st.Seq, st.LastEval, cut
		}
	}
	if next.Backlog {
		next.Floor = floor
	}
	return facts, next, nil
}

// --- Agent delivery cursor ---
//
// Hooks surface a compact scan delta to the agent with the user's next
// message. The delivery cursor is separate from the scan cursor and
// from status's fixed window: an agent consuming a delta can never hide
// anything from the human surfaces.

type deltaState struct {
	LastDelivered time.Time `json:"last_delivered"`
}

func deltaStatePath(root string) string { return filepath.Join(root, "scan-delta.json") }

// LastDelivered returns when a scan delta was last handed to an agent.
func LastDelivered(root string) time.Time {
	data, err := os.ReadFile(deltaStatePath(root))
	if err != nil {
		return time.Time{}
	}
	var st deltaState
	if json.Unmarshal(data, &st) != nil {
		return time.Time{}
	}
	return st.LastDelivered
}

// SetLastDelivered records a delta delivery.
func SetLastDelivered(root string, t time.Time) error {
	data, _ := json.Marshal(deltaState{LastDelivered: t.UTC()})
	return os.WriteFile(deltaStatePath(root), data, 0600)
}

// Delta lists what changed since a moment: pending drafts to offer and
// auto-shares to announce.
type Delta struct {
	Drafts     []Item
	AutoShared []Item
}

// Empty reports whether there is nothing to deliver.
func (d Delta) Empty() bool { return len(d.Drafts) == 0 && len(d.AutoShared) == 0 }

// DeltaSince collects scan results created after t.
func DeltaSince(root string, t time.Time) (Delta, error) {
	var d Delta
	ib, err := Open(root)
	if err != nil {
		return d, err
	}
	defer ib.Close()
	pending, err := ib.List(StatusStaged)
	if err != nil {
		return d, err
	}
	for _, it := range pending {
		// Touched, not Created: a draft that a later scan merged more
		// facts into (UpdateSpan bumps modified, never created) must be
		// re-offered to the agent, not stay invisible after its first
		// delivery.
		if it.Touched().After(t) {
			d.Drafts = append(d.Drafts, it)
		}
	}
	auto, err := ib.List(StatusAutoShared)
	if err != nil {
		return d, err
	}
	for _, it := range auto {
		if it.Touched().After(t) {
			d.AutoShared = append(d.AutoShared, it)
		}
	}
	return d, nil
}

// skipArrived records a scan that evaluated nothing: the cursor moves
// past every fact that has arrived.
func skipArrived(root, dbPath string) {
	st := refreshState{LastEval: time.Now(), ByArrival: true}
	if memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil); err == nil {
		st.Seq, _ = memDB.Store.LastReceived()
		memDB.Close()
	}
	saveScanState(root, st)
}
