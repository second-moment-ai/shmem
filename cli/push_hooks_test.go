package cli

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestPushCandidatesFrom(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	fact := func(id string, src types.Source, project, session string, age time.Duration) types.Fact {
		return types.Fact{
			ID: types.FactID(id), Source: src, Project: project, Timestamp: now.Add(-age),
			Content:  "content " + id,
			Metadata: map[string]string{"session_id": session},
		}
	}
	res := types.RecallResult{
		Facts: []types.Fact{
			fact("keep-user", types.SourceUser, "proj", "old", 48*time.Hour),
			fact("keep-llm", types.SourceLLM, "", "old", time.Hour),
			fact("tool", types.SourceTool, "proj", "old", time.Hour),
			fact("other-project", types.SourceUser, "elsewhere", "old", time.Hour),
			fact("same-session-recent", types.SourceUser, "proj", "s1", 5*time.Minute),
			fact("keep-same-session-old", types.SourceUser, "proj", "s1", 2*time.Hour),
			fact("pushed", types.SourceUser, "proj", "old", time.Hour),
			fact("unmatched", types.SourceUser, "proj", "old", time.Hour),
		},
		Unmatched: map[types.FactID]bool{"unmatched": true},
	}
	got := pushCandidatesFrom(res, "s1", "proj", map[string]bool{"pushed": true}, now)
	var ids []string
	for _, c := range got {
		ids = append(ids, c.FactID)
	}
	want := []string{"keep-user", "keep-llm", "keep-same-session-old"}
	if len(ids) != len(want) {
		t.Fatalf("candidates %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("candidates %v, want %v", ids, want)
		}
	}
}
