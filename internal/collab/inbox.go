package collab

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/types"
)

// What the sweep finds for this user is delivered by push (see
// internal/push): it goes to push's user queue as notes, and the next
// prompt or tool-use hook of any session hands it to the agent and logs
// it in push's delivered log. collab keeps only its sweep cursor.

// State is the local collab state: the arrival cursor the sweep resumes
// from, and when it last ran.
type State struct {
	Cursor  int64 `json:"cursor"`
	Started bool  `json:"started"`
	// LastSweep is when the sweep last started, so hooks start one only
	// when it is due.
	LastSweep time.Time `json:"last_sweep"`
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

// update applies fn to the state under a file lock.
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

// SweepDue reports whether the last sweep started longer than every ago.
func SweepDue(every time.Duration) bool {
	return time.Since(loadState().LastSweep) >= every
}

// MarkSweepStarted records a sweep as started, so hooks firing while it
// runs don't start another.
func MarkSweepStarted() {
	_ = update(func(st *State) { st.LastSweep = time.Now() })
}

// deliver puts notes in push's user queue.
func deliver(notes []push.Note) error {
	return push.EnqueueUser(projects.GetShmemRoot(), notes)
}

// Seen drops queued notes about the given facts: the user has already
// seen or answered them.
func Seen(ids []string) { push.DropUser(projects.GetShmemRoot(), ids) }

// noteFor is the push note for a nudge or conflict a teammate sent.
func noteFor(f types.Fact, followUp bool) push.Note {
	kind := push.KindNudge
	switch {
	case f.Metadata[MetaStatus] == StatusResolved:
		kind = push.KindResolved
	case followUp:
		kind = push.KindFollowUp
	case f.Metadata[MetaKind] == KindConflict:
		kind = push.KindConflict
	}
	text := fmt.Sprintf("from %s's agent: %s", Author(f), Snippet(f.Content, 400))
	if kind == push.KindConflict {
		text = fmt.Sprintf("flagged by %s's agent: %s", Author(f), Snippet(f.Content, 400))
	}
	return push.Note{ID: push.NewID(), Kind: kind, Text: text, FactID: string(f.ID), Trigger: "collab", Created: time.Now().UTC()}
}

// conflictNote is the push note for a conflict this machine found.
func conflictNote(id types.FactID, why string) push.Note {
	return push.Note{ID: push.NewID(), Kind: push.KindConflict, Text: "found here: " + why,
		FactID: string(id), Trigger: "collab", Created: time.Now().UTC()}
}
