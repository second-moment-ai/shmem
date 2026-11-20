package sharing

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestCollapseTool(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"call and output", "[Bash] go test ./...\nok  pkg/a 0.1s\n/home/user/src/pkg/b FAIL", "[Bash] go test ./...\n" + ToolOutputOmitted},
		{"call only", "[Read] internal/qa/qa.go", "[Read] internal/qa/qa.go"},
		{"blank output", "[Edit] main.go\n  \n", "[Edit] main.go"},
		{"surrounding space", "\n  [Grep] TODO in .\nmain.go:3: TODO\n", "[Grep] TODO in .\n" + ToolOutputOmitted},
	} {
		if got := CollapseTool(tc.in); got != tc.want {
			t.Errorf("%s: CollapseTool = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCollapseToolClipsLongCall(t *testing.T) {
	call := "[mcp__x__y] " + strings.Repeat("é", maxToolCallChars)
	got := CollapseTool(call + "\n{\"ok\":true}")
	first, _, _ := strings.Cut(got, "\n")
	if !utf8.ValidString(first) || !strings.HasSuffix(first, " …") {
		t.Fatalf("clipped call = %q, want valid UTF-8 ending in an ellipsis", first)
	}
	if len(first) > maxToolCallChars+len(" …") {
		t.Fatalf("clipped call is %d bytes, want at most %d", len(first), maxToolCallChars+len(" …"))
	}
}

// insertToolFact adds a tool fact with output to p's store.
func insertToolFact(t *testing.T, p Publisher, content string) types.FactID {
	t.Helper()
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	id, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: content, Source: types.SourceTool,
		Timestamp: time.Now(), CallerUser: "dan",
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	return id
}

func TestShareCollapsesToolOutput(t *testing.T) {
	p, ids := newTestPublisher(t)
	tool := insertToolFact(t, p, "[Bash] git log -1\ncommit abc123\nAuthor: Alice <alice@example.com>")
	p.CollapseTools = true

	res, err := p.Share([]string{string(ids[0]), string(tool)}, "team-memories")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if len(res.FactIDs) != 2 || res.FactIDs[0] != string(ids[0]) {
		t.Fatalf("shared %v: want the user fact as is, then a stand-in", res.FactIDs)
	}
	if res.FactIDs[1] == string(tool) {
		t.Fatal("the tool fact was shared as is; want a collapsed stand-in")
	}
	facts, err := p.LoadFacts(res.FactIDs[1:])
	if err != nil || len(facts) != 1 {
		t.Fatalf("load stand-in: %v %v", facts, err)
	}
	if want := "[Bash] git log -1\n" + ToolOutputOmitted; facts[0].Content != want {
		t.Fatalf("stand-in = %q, want %q", facts[0].Content, want)
	}
	if facts[0].Source != types.SourceTool {
		t.Fatalf("stand-in source = %q, want tool", facts[0].Source)
	}
	if res.LedgerEntries[1].Refs["redacted_source"] != string(tool) {
		t.Fatalf("ledger refs = %v, want redacted_source naming the tool fact", res.LedgerEntries[1].Refs)
	}

	// The preview shows the same thing.
	shipped, _, err := p.PreviewShip(facts, "team-memories")
	if err != nil || shipped[0].Content != facts[0].Content {
		t.Fatalf("preview = %v %v", shipped, err)
	}
}

func TestShareKeepsToolOutputUnlessCollapsing(t *testing.T) {
	p, _ := newTestPublisher(t)
	content := "[Bash] shmem ask \"why\"\nNo facts matched."
	tool := insertToolFact(t, p, content)

	res, err := p.Share([]string{string(tool)}, "team-memories")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if len(res.FactIDs) != 1 || res.FactIDs[0] != string(tool) {
		t.Fatalf("shared %v, want the tool fact itself", res.FactIDs)
	}
}
