package view

import (
	"context"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/store"
)

type diagnoser struct {
	familyDreamer
	diag []string
}

func (d *diagnoser) Generate(prompt string) (string, error) {
	if strings.Contains(prompt, "Diagnose before you write") {
		d.mu.Lock()
		d.diag = append(d.diag, prompt)
		d.mu.Unlock()
		return "Recognize: webapp merges\nDiagnosis: s2 squashed; never squash (explains s1, s2)\nWhat fails: s2", nil
	}
	return d.familyDreamer.Generate(prompt)
}

func TestDiagnoseRewritesRowsWithJudgedFailures(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	d := &diagnoser{}
	m, err := NewMaintainer(st, d, Options{Settle: -1, Flush: true, Families: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateV2(context.Background()); err != nil {
		t.Fatal(err)
	}
	lessons := len(d.prompts["lesson"])
	n, err := m.Diagnose(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The family row has a pass and a failure; the project row is
	// drillable too. scope rows are not.
	if n != 2 || len(d.diag) != 2 {
		t.Fatalf("diagnosed %d rows in %d calls, want 2", n, len(d.diag))
	}
	var task string
	for _, p := range d.diag {
		if strings.Contains(p, `"task:webapp-merge"`) {
			task = p
		}
	}
	if !strings.Contains(task, "[deliverable] (llm) Merged the branch") || !strings.Contains(task, "2 sessions (1 passed, 1 failed") {
		t.Fatalf("diagnosis prompt lacks the raw records or counts:\n%s", task)
	}
	var row store.ViewRow
	rows, _ := st.ViewRows("")
	for _, r := range rows {
		if r.Key == "task:webapp-merge" {
			row = r
		}
	}
	if !strings.Contains(row.Summary, "Diagnosis: s2 squashed") {
		t.Fatalf("row not rewritten: %q", row.Summary)
	}
	if len(d.prompts["lesson"]) <= lessons {
		t.Fatal("lesson layer not rewritten after diagnosis")
	}
}
