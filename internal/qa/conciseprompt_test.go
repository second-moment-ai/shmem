package qa

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Ask builds the chat prompt (concise=false) by default; with ConcisePrompt
// it builds the benchmark's concise prompt instead, from the same question,
// context and type.
func TestAsk_ConcisePromptOptionBuildsConcisePrompt(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "a", Content: "the parquet export runs in the nightly job", Source: types.SourceUser,
			Timestamp: now.Add(-24 * time.Hour), Metadata: map[string]string{}},
	}
	q := "where does the parquet export run?"

	p, cap := newTestPipeline(t, facts, "the nightly job")
	if _, err := p.Ask(q, 10, nil, AskOptions{Now: now}); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	chat := cap.lastPrompt
	if _, err := p.Ask(q, 10, nil, AskOptions{Now: now, ConcisePrompt: true}); err != nil {
		t.Fatalf("Ask (ConcisePrompt): %v", err)
	}
	concise := cap.lastPrompt

	if chat == concise {
		t.Fatalf("ConcisePrompt changed nothing; both Ask calls sent the same prompt")
	}
	rec, err := p.DB.Recall(q, 10, 0, db.RecallOptions{})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	ctx := FormatContextFor(rec.Facts, 0, nil)
	today := now.Format("2006/01/02")
	if want := BuildPrompt(q, ctx, QuestionDefault, today, true); concise != want {
		t.Fatalf("ConcisePrompt did not send BuildPrompt(concise=true)\ngot:\n%s\nwant:\n%s", concise, want)
	}
	if want := BuildPrompt(q, ctx, QuestionDefault, today, false); chat != want {
		t.Fatalf("default Ask did not send BuildPrompt(concise=false)\ngot:\n%s\nwant:\n%s", chat, want)
	}
}
