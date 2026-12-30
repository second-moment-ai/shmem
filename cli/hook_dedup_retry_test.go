package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Two captures with the same content and caller in the same clock tick
// get the same hosted dedup_key. The second must still be stored, as its
// own fact with a later timestamp, not dropped or reported as a failure.
func TestInsertRetryingDedup_StoresTheRacingCapture(t *testing.T) {
	memDB, err := db.Open(filepath.Join(t.TempDir(), "shmem.db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer memDB.Close()

	tick := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
	// insert stands in for SyncedMemoryDB.prepare: it keys the fact by
	// content, caller and timestamp, filling the timestamp when unset.
	insert := func(f types.Fact) (bool, error) {
		if f.Timestamp.IsZero() {
			f.Timestamp = tick
		}
		f.DedupKey = sync.ComputeDedupKey(f.Content, f.CallerUser, f.Timestamp)
		_, logged, err := memDB.InsertFactWithLog(f, nil)
		return logged, err
	}
	first := types.Fact{ID: types.NewFactID(), Content: "[Bash] wc -l trace.jsonl", Source: types.SourceTool, CallerUser: "alice", Project: "alpha"}
	second := first
	second.ID = types.NewFactID()
	second.Project = "beta"

	if _, err := insert(first); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if _, err := insert(second); !errors.Is(err, store.ErrDuplicateDedupKey) {
		t.Fatalf("plain second insert: err = %v, want ErrDuplicateDedupKey", err)
	}
	later := tick.Add(time.Microsecond)
	if _, err := insertRetryingDedup(insert, second, func() time.Time { return later }); err != nil {
		t.Fatalf("insertRetryingDedup: %v", err)
	}
	got, err := memDB.Store.Get(second.ID)
	if err != nil || got == nil {
		t.Fatalf("second capture not stored: %v", err)
	}
	if !got.Timestamp.Equal(later) || got.Project != "beta" {
		t.Errorf("stored second capture at %v in %q, want %v in beta", got.Timestamp, got.Project, later)
	}
}

// The retry is for a dedup_key conflict only, and it gives up after
// maxDedupAttempts.
func TestInsertRetryingDedup_Bounds(t *testing.T) {
	dup := fmt.Errorf("store add: insert fact: %w: UNIQUE constraint failed", store.ErrDuplicateDedupKey)
	other := errors.New("database is locked")
	now := func() time.Time { return time.Unix(1, 0) }

	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"success", nil, 1},
		{"other error", other, 1},
		{"always duplicate", dup, maxDedupAttempts},
	} {
		calls := 0
		_, err := insertRetryingDedup(func(types.Fact) (bool, error) {
			calls++
			return false, tc.err
		}, types.Fact{}, now)
		if calls != tc.calls || err != tc.err {
			t.Errorf("%s: %d calls, err %v; want %d calls, err %v", tc.name, calls, err, tc.calls, tc.err)
		}
	}
}
