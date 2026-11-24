package staging

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

const collapseRules = `
rules:
  - title: work
    criteria: engineering work
  - title: bug-reports
    criteria: the tool misbehaving, with its exact output
    tool-output: keep
projects:
  - project: app
    rules:
      - title: app-notes
        criteria: notes on the app
        tool-output: collapse
`

func TestRulesCollapseTools(t *testing.T) {
	cfg, err := ParseRules([]byte(collapseRules))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rule, project string
		want          bool
	}{
		{"work", "", true},            // unset: collapse
		{"bug-reports", "", false},    // keep
		{"app-notes", "app", true},    // explicit collapse, project rule
		{"renamed-away", "", true},    // no such rule: collapse
		{"bug-reports", "app", false}, // globals apply in every project
	} {
		if got := cfg.CollapseTools(tc.rule, tc.project); got != tc.want {
			t.Errorf("CollapseTools(%q, %q) = %v, want %v", tc.rule, tc.project, got, tc.want)
		}
	}
}

// A raw nomination's preview shows its tool calls as they would ship:
// collapsed under a rule that doesn't keep output, verbatim under one
// that does.
func TestPreviewCollapsesToolOutputByRule(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	if err := os.WriteFile(filepath.Join(root, "share-rules.yml"), []byte(collapseRules), 0600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "db")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(content string, src types.Source) string {
		id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: src,
			Timestamp: time.Now(), CallerUser: "dan"})
		if err != nil {
			t.Fatal(err)
		}
		return string(id)
	}
	ask := mk("why does the search come back empty?", types.SourceUser)
	run := mk("[Bash] tool search widgets\nNo results.\n/home/user/.cache/tool/index", types.SourceTool)
	memDB.Save()
	memDB.Close()

	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []Item{
		{ID: "n-work", Title: "work", Rule: "work", Target: "team", SourceIDs: []string{ask, run}},
		{ID: "n-bug", Title: "bug", Rule: "bug-reports", Target: "bugs", SourceIDs: []string{run, ask}},
	} {
		if _, err := ib.Add(it); err != nil {
			t.Fatal(err)
		}
	}
	ib.Close()

	p, err := PreviewNomination(root, dbPath, "n-work", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.Facts[1].Content, "[Bash] tool search widgets\n"+sharing.ToolOutputOmitted; got != want {
		t.Errorf("work preview tool fact = %q, want %q", got, want)
	}
	if p.Facts[0].Content != "why does the search come back empty?" {
		t.Errorf("work preview user fact = %q, want it unchanged", p.Facts[0].Content)
	}
	if !NominationCollapsesTools(root, "n-work") || NominationCollapsesTools(root, "n-bug") {
		t.Error("NominationCollapsesTools should follow each nomination's rule")
	}

	p, err = PreviewNomination(root, dbPath, "n-bug", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range p.Facts {
		if f.Source == types.SourceTool && f.Content != "[Bash] tool search widgets\nNo results.\n~/.cache/tool/index" {
			t.Errorf("bug preview tool fact = %q, want the output kept, its path scrubbed", f.Content)
		}
	}
}
