package collab

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Item is one thing waiting to be told to this user's agent.
type Item struct {
	ID     string   `json:"id"`           // the nudge or conflict fact
	Kind   string   `json:"kind"`         // KindNudge or KindConflict
	From   string   `json:"from"`         // who wrote it ("" for one this machine detected)
	Text   string   `json:"text"`         // the nudge's words, or the conflict's reason
	Re     []string `json:"re,omitempty"` // the facts it is about
	Status string   `json:"status,omitempty"`
	// FollowUp is set when the nudge answers another nudge or conflict.
	FollowUp bool   `json:"follow_up,omitempty"`
	Project  string `json:"project,omitempty"`
}

// State is the local collab state: the arrival cursor the sweep resumes
// from, and the inbox the prompt hook empties.
type State struct {
	Cursor  int64 `json:"cursor"`
	Started bool  `json:"started"`
	// LastSweep is when the sweep last ran, so hooks start one only when
	// it is due.
	LastSweep time.Time `json:"last_sweep"`
	Inbox     []Item    `json:"inbox,omitempty"`
}

func statePath() string { return filepath.Join(projects.GetShmemRoot(), "collab.json") }

func loadState() State {
	var st State
	if data, err := os.ReadFile(statePath()); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func saveState(st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := statePath()
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// update applies fn to the state under a file lock: the sweep (in a
// detached pull) and the prompt hook change it from separate processes.
func update(fn func(*State)) error {
	release, err := lockState(statePath() + ".lock")
	if err != nil {
		return err
	}
	defer release()
	st := loadState()
	fn(&st)
	return saveState(st)
}

// Take empties the inbox, returning what it held.
func Take() []Item {
	var took []Item
	_ = update(func(st *State) {
		took = st.Inbox
		st.Inbox = nil
	})
	return took
}

// Drop removes the inbox items about the given facts: the user has
// already seen or answered them.
func Drop(ids []string) {
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	_ = update(func(st *State) {
		kept := st.Inbox[:0]
		for _, it := range st.Inbox {
			if !gone[it.ID] {
				kept = append(kept, it)
			}
		}
		st.Inbox = kept
	})
}

// SweepDue reports whether the last sweep is older than every.
func SweepDue(every time.Duration) bool {
	return time.Since(loadState().LastSweep) >= every
}

// MarkSweepStarted records a sweep as started, so hooks firing while it
// runs don't start another.
func MarkSweepStarted() {
	_ = update(func(st *State) { st.LastSweep = time.Now() })
}

// Peek returns the inbox without emptying it.
func Peek() []Item { return loadState().Inbox }

func addItems(items []Item) error {
	if len(items) == 0 {
		return nil
	}
	return update(func(st *State) {
		seen := map[string]bool{}
		for _, it := range st.Inbox {
			seen[it.ID] = true
		}
		for _, it := range items {
			if !seen[it.ID] {
				st.Inbox = append(st.Inbox, it)
				seen[it.ID] = true
			}
		}
	})
}
