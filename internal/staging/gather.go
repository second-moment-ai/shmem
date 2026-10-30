package staging

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// GatherFacts pulls facts for evaluation and distillation windows,
// excluding derived kinds (share-events, distillation outputs) and
// foreign-authored replicas — the window is about selfUser's own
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
	out := facts[:0]
	for _, f := range facts {
		if f.Metadata["kind"] == "share-event" {
			continue
		}
		if f.Metadata["distilled_from"] != "" {
			continue // pipeline outputs, not session activity
		}
		if f.Metadata["via"] != "" {
			// Replicated bytes (sweep/pull/wire) are never this user's
			// own session activity — and the marker is local trust
			// state, so a spoofed author field can't smuggle foreign
			// content into the nomination window.
			continue
		}
		if selfUser != "" && f.CallerUser != "" && f.CallerUser != selfUser && f.OwnerUser != selfUser {
			continue // a teammate's replica, not this user's work
		}
		out = append(out, f)
	}
	return out, nil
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
