package sharing

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A share is titled by its earliest line that isn't a tool call: the
// call says nothing about the moment.
func TestShareTitle(t *testing.T) {
	t0 := time.Now()
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Second) }
	call := func(i int, c string) types.Fact {
		return types.Fact{Content: c, Source: types.SourceTool, Timestamp: at(i)}
	}
	said := func(i int, c string) types.Fact {
		return types.Fact{Content: c, Source: types.SourceUser, Timestamp: at(i)}
	}
	for _, tc := range []struct {
		name  string
		facts []types.Fact
		want  string
	}{
		{"opens with calls", []types.Fact{call(0, "[Bash] cd repo\nok"), call(1, "[Read] x.go"), said(2, "Why does the importer drop rows?\nmore")},
			"Why does the importer drop rows?"},
		{"time order, not slice order", []types.Fact{said(3, "later"), call(0, "[Bash] cd repo"), said(1, "earlier")}, "earlier"},
		{"all calls", []types.Fact{call(1, "[Read] x.go"), call(0, "[Bash] cd repo\nok")}, "[Bash] cd repo"},
		{"imported paragraph is text", []types.Fact{
			{Content: "[x] done item", Source: types.SourceTool, Timestamp: at(0), Metadata: map[string]string{"source_file": "notes.md"}},
			said(1, "next")}, "[x] done item"},
		{"blank text is skipped", []types.Fact{call(0, "[Bash] ls"), said(1, "   "), said(2, "Found it")}, "Found it"},
		{"narration headline", []types.Fact{call(0, "[Bash] ls"),
			{Content: WithHeadline("Importer rows", "User asked why."), Source: types.SourceUser, Timestamp: at(1),
				Metadata: map[string]string{types.MetaNarrated: "true"}}}, "Importer rows"},
		{"subagent report as stored", []types.Fact{call(0, "[Bash] ls"),
			call(1, `[SubagentHandback] {"message":"I reviewed the plan. It holds up.\n\nDetails follow."}`)}, "I reviewed the plan. It holds up."},
		{"subagent report as shipped", []types.Fact{call(0, "[SubagentHandback]\nBoth arms pass the keep rule.")}, "Both arms pass the keep rule."},
		{"hand-back relayed by the user", []types.Fact{said(0, "[Subagent hand-back]\n\nThe review found two bugs.")}, "The review found two bugs."},
		{"a tag with text after it stays", []types.Fact{said(0, "[WIP] parser rewrite")}, "[WIP] parser rewrite"},
		{"none", nil, ""},
	} {
		if got := ShareTitle(tc.facts); got != tc.want {
			t.Errorf("%s: ShareTitle = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Only a narrated line's "# " opener is a headline; it survives the
// trip to a reader in another account, where narration_title does not.
func TestNarrationHeadline(t *testing.T) {
	meta := map[string]string{types.MetaNarrated: "true", "narration_title": "Importer rows"}
	line := types.Fact{Content: WithHeadline("Importer\n rows ", "User asked why."), Metadata: meta}
	if line.Content != "# Importer rows\nUser asked why." {
		t.Fatalf("WithHeadline = %q", line.Content)
	}
	reader := line
	reader.Metadata = store.AudienceMetadata(meta)
	if reader.Metadata["narration_title"] != "" {
		t.Fatalf("narration_title crossed: %v", reader.Metadata)
	}
	for _, f := range []types.Fact{line, reader} {
		title, body, ok := NarrationHeadline(f)
		if !ok || title != "Importer rows" || body != "User asked why." {
			t.Errorf("NarrationHeadline(%v) = %q, %q, %v", f.Metadata, title, body, ok)
		}
	}
	plain := types.Fact{Content: "# My notes\nbody"}
	if _, body, ok := NarrationHeadline(plain); ok || body != plain.Content {
		t.Errorf("a speaker's own heading was split: %q %v", body, ok)
	}
	if WithHeadline("", "line") != "line" {
		t.Error("no title should leave the line alone")
	}
}

// The share log titles a share from the facts of it this machine holds,
// skipping calls, and reads as retracted only when none are left.
func TestShareLogTitlesFromHeldFacts(t *testing.T) {
	p, _ := newTestPublisher(t)
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	var ids []string
	for i, f := range []types.Fact{
		{Content: "[Bash] cd repo\nok", Source: types.SourceTool},
		{Content: "Root cause: the clamp used Refill", Source: types.SourceLLM},
		{Content: "[Bash] go test ./...", Source: types.SourceTool},
	} {
		f.ID, f.Timestamp, f.CallerUser = types.NewFactID(), t0.Add(time.Duration(i)*time.Second), "dan"
		id, ierr := memDB.InsertFact(f)
		if ierr != nil {
			t.Fatal(ierr)
		}
		ids = append(ids, string(id))
	}
	memDB.Save()
	memDB.Close()

	res, err := p.Share(ids, "team-memories")
	if err != nil {
		t.Fatal(err)
	}
	if res.Snippet != "Root cause: the clamp used Refill" {
		t.Errorf("share result snippet = %q", res.Snippet)
	}
	title := func() string {
		t.Helper()
		rows, err := p.ShareLog("", time.Time{}, false)
		if err != nil || len(rows) != 1 {
			t.Fatalf("share log = %+v, %v", rows, err)
		}
		return rows[0].Snippet
	}
	if got := title(); got != "Root cause: the clamp used Refill" {
		t.Errorf("title = %q, want the first line that isn't a call", got)
	}
	// A reader still syncing holds part of the share.
	if _, err := p.Delete(res.FactIDs[:1]); err != nil {
		t.Fatal(err)
	}
	if got := title(); got != "Root cause: the clamp used Refill" {
		t.Errorf("with the first fact gone, title = %q", got)
	}
	if _, err := p.Delete(res.FactIDs[1:]); err != nil {
		t.Fatal(err)
	}
	if got := title(); got != "(retracted)" {
		t.Errorf("with every fact gone, title = %q", got)
	}
}
