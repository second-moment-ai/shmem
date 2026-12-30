package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestLatestTurnInSession(t *testing.T) {
	s := newTestStore(t)
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	n := 0
	add := func(id string, src types.Source, session, project string, meta map[string]string) {
		t.Helper()
		m := map[string]string{"session_id": session}
		for k, v := range meta {
			m[k] = v
		}
		n++
		f := types.Fact{ID: types.FactID(id), Content: id, Source: src, Project: project,
			Timestamp: base.Add(time.Duration(n) * time.Minute), Metadata: m}
		if err := s.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	latest := func(session, project string, lookback int) string {
		t.Helper()
		f, err := s.LatestTurnInSession(session, project, lookback)
		if err != nil {
			t.Fatal(err)
		}
		if f == nil {
			return ""
		}
		return string(f.ID)
	}

	add("prompt", types.SourceUser, "s1", "p1", nil)
	add("reply", types.SourceLLM, "s1", "p1", nil)
	add("tool", types.SourceTool, "s1", "p1", nil)
	add("stand-in", types.SourceLLM, "s1", "p1", map[string]string{"redacted_by": "share"})
	add("edited-copy", types.SourceLLM, "s1", "p1", map[string]string{"distilled_from": "reply"})
	add("other-project", types.SourceLLM, "s1", "p2", nil)
	add("other-session", types.SourceLLM, "s2", "p1", nil)

	// Tool facts, share stand-ins and copies, other projects, and other sessions are
	// not turns of this conversation here.
	if got := latest("s1", "p1", 100); got != "reply" {
		t.Errorf("latest turn = %q, want reply", got)
	}
	if got := latest("s1", "p2", 100); got != "other-project" {
		t.Errorf("latest turn in p2 = %q, want other-project", got)
	}
	// Only the last four rows are in range, and none is an s1 turn in p1.
	if got := latest("s1", "p1", 4); got != "" {
		t.Errorf("lookback 4 found %q, want nothing", got)
	}
	// A user prompt newer than the reply is returned as itself, so the
	// caller can tell the reply in between was never captured.
	add("next-prompt", types.SourceUser, "s1", "p1", nil)
	if got := latest("s1", "p1", 100); got != "next-prompt" {
		t.Errorf("latest turn = %q, want next-prompt", got)
	}
}
