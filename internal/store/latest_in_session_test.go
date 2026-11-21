package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestLatestInSession(t *testing.T) {
	s := newTestStore(t)
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	add := func(id string, src types.Source, session string, i int) {
		t.Helper()
		f := types.Fact{ID: types.FactID(id), Content: id, Source: src, Timestamp: base.Add(time.Duration(i) * time.Minute),
			Metadata: map[string]string{"session_id": session}}
		if err := s.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	add("old-reply", types.SourceLLM, "s1", 0)
	add("new-reply", types.SourceLLM, "s1", 1)
	add("tool", types.SourceTool, "s1", 2)
	add("other-session", types.SourceLLM, "s2", 3)

	got, err := s.LatestInSession("s1", types.SourceLLM, 100)
	if err != nil || got == nil || got.Content != "new-reply" {
		t.Fatalf("LatestInSession(s1) = %v, %v; want new-reply", got, err)
	}
	// Only the last two rows are in range, and neither is an s1 reply.
	if got, err := s.LatestInSession("s1", types.SourceLLM, 2); err != nil || got != nil {
		t.Errorf("lookback 2 found %v, %v; want nothing", got, err)
	}
	if got, err := s.LatestInSession("s3", types.SourceLLM, 100); err != nil || got != nil {
		t.Errorf("unknown session found %v, %v; want nothing", got, err)
	}
}
