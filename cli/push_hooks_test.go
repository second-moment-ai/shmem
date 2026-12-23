package cli

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestPushCandidatesFrom(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	fact := func(id string, src types.Source, owner, session string, age time.Duration) types.Fact {
		return types.Fact{
			ID: types.FactID(id), Source: src, OwnerUser: owner, Timestamp: now.Add(-age),
			Content:  "content " + id,
			Metadata: map[string]string{"session_id": session},
		}
	}
	mine := func(f types.Fact) bool { return f.OwnerUser == "me" }

	recentShared := []types.Fact{
		fact("own-recent", types.SourceUser, "me", "old", time.Hour), // not a teammate's: left to the main pool
		fact("share-1", types.SourceUser, "dan", "x", time.Hour),
		fact("share-tool", types.SourceTool, "dan", "x", time.Hour),
		fact("share-2", types.SourceLLM, "dan", "x", 2*time.Hour),
		fact("share-3", types.SourceUser, "tyler", "x", 3*time.Hour),
		fact("share-4", types.SourceUser, "tyler", "x", 4*time.Hour),
		fact("share-5", types.SourceUser, "tyler", "x", 5*time.Hour), // over maxShareCandidates
	}
	main := []types.Fact{
		fact("share-1", types.SourceUser, "dan", "x", time.Hour), // already taken
		fact("keep-user", types.SourceUser, "me", "old", 48*time.Hour),
		fact("tool", types.SourceTool, "me", "old", time.Hour),
		fact("same-session-recent", types.SourceUser, "me", "s1", 5*time.Minute),
		fact("keep-same-session-old", types.SourceLLM, "me", "s1", 2*time.Hour),
		fact("pushed", types.SourceUser, "me", "old", time.Hour),
		fact("unmatched", types.SourceUser, "me", "old", time.Hour),
	}
	got := pushCandidatesFrom(recentShared, nil, main, map[types.FactID]bool{"unmatched": true},
		"s1", map[string]bool{"pushed": true}, mine, now)

	want := []struct{ id, from string }{
		{"share-1", "dan"}, {"share-2", "dan"}, {"share-3", "tyler"}, {"share-4", "tyler"},
		{"keep-user", ""}, {"keep-same-session-old", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, w := range want {
		if got[i].FactID != w.id || got[i].From != w.from {
			t.Fatalf("candidate %d = %s from %q, want %s from %q (all: %+v)", i, got[i].FactID, got[i].From, w.id, w.from, got)
		}
	}
}
