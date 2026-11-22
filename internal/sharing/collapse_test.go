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
		Timestamp: time.Now().Add(-48 * time.Hour), CallerUser: "dan",
		Metadata: map[string]string{"session_id": "s-1", "turn_idx": "4"},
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
	orig, err := p.LoadFacts([]string{string(tool)})
	if err != nil || len(orig) != 1 {
		t.Fatalf("load source: %v", err)
	}
	if !facts[0].Timestamp.Equal(orig[0].Timestamp) || facts[0].Metadata["session_id"] != "s-1" || facts[0].Metadata["turn_idx"] != "4" {
		t.Fatalf("stand-in at %v %v, want the source's time %v, session s-1, turn 4",
			facts[0].Timestamp, facts[0].Metadata, orig[0].Timestamp)
	}
	if want := "tool output left out: " + string(tool) + " → " + res.FactIDs[1]; len(res.RedactionNotes) != 1 || res.RedactionNotes[0] != want {
		t.Fatalf("notes = %q, want [%q]: a collapse is not a redaction", res.RedactionNotes, want)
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

func TestShipContentCollapsesOnlyToolCalls(t *testing.T) {
	p := Publisher{CollapseTools: true}
	for _, tc := range []struct {
		name     string
		f        types.Fact
		collapse bool
	}{
		{"hook call", types.Fact{Source: types.SourceTool, Content: "[Bash] ls\na\nb"}, true},
		{"mcp call", types.Fact{Source: types.SourceTool, Content: "[mcp__srv__get] {\"id\": 1}\n{}"}, true},
		{"imported paragraph", types.Fact{Source: types.SourceTool, Content: "[notes] A paragraph from a file.\nMore.",
			Metadata: map[string]string{"source_file": "/home/user/notes.md"}}, false},
		{"subagent report", types.Fact{Source: types.SourceTool, Content: "[Agent] Find the flake\nIt is a shared temp dir."}, false},
		{"tool result, no call", types.Fact{Source: types.SourceTool, Content: "No results.\n/home/user/x"}, false},
		{"agent prose", types.Fact{Source: types.SourceLLM, Content: "[Bash] is the tool I ran.\nIt passed."}, false},
	} {
		got := p.ShipContent(tc.f)
		if collapsed := got != tc.f.Content; collapsed != tc.collapse {
			t.Errorf("%s: ShipContent = %q, collapse %v, want %v", tc.name, got, collapsed, tc.collapse)
		}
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

// A redacted nomination's stand-in, once shared, keeps its source from
// being shared raw into the same target next to it.
func TestShareStandInBlocksItsSourceRaw(t *testing.T) {
	p, ids := newTestPublisher(t)
	src, err := p.LoadFacts([]string{string(ids[0])})
	if err != nil || len(src) != 1 {
		t.Fatalf("load source: %v", err)
	}
	stand, err := p.MintStandIn(src[0], "Talked to [client] about pricing.")
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Share([]string{string(stand)}, "team-memories")
	if err != nil {
		t.Fatalf("share the stand-in: %v", err)
	}
	if got := res.LedgerEntries[0].Refs["redacted_source"]; got != string(ids[0]) {
		t.Fatalf("redacted_source = %q, want the stand-in's source %s", got, ids[0])
	}
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err == nil || !strings.Contains(err.Error(), "redacted stand-in") {
		t.Fatalf("sharing the source raw next to its stand-in: err = %v, want refused", err)
	}
	// So is a second stand-in for the same source.
	again, err := p.MintStandIn(src[0], "Talked to [client] about [amount].")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Share([]string{string(again)}, "team-memories"); err == nil || !strings.Contains(err.Error(), "redacted stand-in") {
		t.Fatalf("sharing a second stand-in for the source: err = %v, want refused", err)
	}
}

func TestStandInKeepsNarratedMark(t *testing.T) {
	p, _ := newTestPublisher(t)
	f := types.Fact{Content: "Dan said the deploy key lives in ~/.keys.", Source: types.SourceUser,
		Metadata: map[string]string{types.MetaNarrated: "true", "session_id": "s1", "narration_title": "t"}}
	s := p.standIn(f, "Dan said the deploy key lives in [redacted].", "share-filter")
	if !types.IsNarrated(s) {
		t.Fatalf("stand-in for a narrated line lost its mark: %v", s.Metadata)
	}
	if s.Metadata["narration_title"] != "" {
		t.Fatalf("stand-in copied the narration title: %v", s.Metadata)
	}
	plain := p.standIn(types.Fact{Content: "x", Source: types.SourceUser}, "y", "share-filter")
	if types.IsNarrated(plain) {
		t.Fatal("stand-in for an ordinary fact is marked narrated")
	}
}
