package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func TestParseIncludeSpec(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{".md,.txt", []string{".md", ".txt"}},
		{"md,txt", []string{".md", ".txt"}},
		{" .md , .txt ", []string{".md", ".txt"}},
		{".MD,.TXT", []string{".md", ".txt"}},
		{".md", []string{".md"}},
		{",,.md,,", []string{".md"}},
	}
	for _, tc := range tests {
		got := parseIncludeSpec(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseIncludeSpec(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestSplitFileParagraphs(t *testing.T) {
	in := "First paragraph.\n\nSecond paragraph.\n\n\n  Third with leading whitespace.\n  continues here.\n\nFourth."
	got := splitFileParagraphs(in, false)
	want := []fileParagraph{
		{text: "First paragraph."},
		{text: "Second paragraph."},
		{text: "Third with leading whitespace. continues here."},
		{text: "Fourth."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("splitFileParagraphs mismatch:\nwant %+v\n got %+v", want, got)
	}
}

func TestSplitFileParagraphs_MarkdownHeadings(t *testing.T) {
	in := "Intro before any heading.\n\n# Overview\n\nTop-level paragraph.\n\n## Current Focus\n\nNested paragraph.\n\n### Details ###\n\nDeep paragraph.\n\n## Next Steps\n\nSibling paragraph.\n\n# History\n\nReset paragraph."
	got := splitFileParagraphs(in, true)
	want := []fileParagraph{
		{text: "Intro before any heading."},
		{headings: []string{"Overview"}, text: "Top-level paragraph."},
		{headings: []string{"Overview", "Current Focus"}, text: "Nested paragraph."},
		{headings: []string{"Overview", "Current Focus", "Details"}, text: "Deep paragraph."},
		{headings: []string{"Overview", "Next Steps"}, text: "Sibling paragraph."},
		{headings: []string{"History"}, text: "Reset paragraph."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("markdown heading split mismatch:\nwant %+v\n got %+v", want, got)
	}
}

func TestSplitFileParagraphs_PlainTextIgnoresHashes(t *testing.T) {
	in := "# not a heading in txt mode\n\nBody paragraph."
	got := splitFileParagraphs(in, false)
	want := []fileParagraph{
		{text: "# not a heading in txt mode"},
		{text: "Body paragraph."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("plain-text split mismatch:\nwant %+v\n got %+v", want, got)
	}
}

func TestFactsFromFile_PrefixesTitleAndHeadingPath(t *testing.T) {
	// Regression test for facts losing filename/heading context: a fact
	// under "Current Focus" in "Brian LeVee.md" must contain "Brian" even
	// though the paragraph text never mentions it.
	dir := t.TempDir()
	p := filepath.Join(dir, "Brian LeVee.md")
	content := "# Brian LeVee\n\n## Current Focus\n\nDriving the Agent 2.0 launch-readiness review."
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	facts, err := factsFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	want := "[Brian LeVee: Brian LeVee > Current Focus] Driving the Agent 2.0 launch-readiness review."
	if facts[0].Content != want {
		t.Errorf("content mismatch:\nwant %q\n got %q", want, facts[0].Content)
	}
	if facts[0].Metadata["section"] != "Brian LeVee > Current Focus" {
		t.Errorf("section metadata mismatch: %q", facts[0].Metadata["section"])
	}
}

func TestFactsFromFile_TxtPrefixesTitleOnly(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "meeting-notes.txt")
	if err := os.WriteFile(p, []byte("Discussed the Q3 roadmap with the team."), 0644); err != nil {
		t.Fatal(err)
	}
	facts, err := factsFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	want := "[meeting-notes] Discussed the Q3 roadmap with the team."
	if facts[0].Content != want {
		t.Errorf("content mismatch:\nwant %q\n got %q", want, facts[0].Content)
	}
	if _, ok := facts[0].Metadata["section"]; ok {
		t.Errorf("txt fact should have no section metadata, got %q", facts[0].Metadata["section"])
	}
}

func TestExpandInputPath_File(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "explicit.log")
	if err := os.WriteFile(p, []byte("ignored ext, but explicit"), 0644); err != nil {
		t.Fatal(err)
	}

	// Explicitly-named files are returned regardless of extension filter.
	got, _, err := expandInputPath(p, []string{".md", ".txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{p}) {
		t.Errorf("explicit file should be returned: got %v", got)
	}
}

func TestExpandInputPath_DirectoryRecursion(t *testing.T) {
	dir := t.TempDir()
	mkfile := func(rel, content string) string {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return full
	}
	a := mkfile("top.md", "x")
	b := mkfile("sub/nested.md", "x")
	mkfile("sub/skip.log", "x")
	mkfile("sub/skip.tmp", "x")

	got, _, err := expandInputPath(dir, []string{".md"})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	want := []string{a, b}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("directory walk mismatch:\nwant %+v\n got %+v", want, got)
	}
}

func TestFactsFromFile_TimestampStableAcrossReads(t *testing.T) {
	// Same file, two reads — facts must have the same timestamp so dedup
	// works on re-import.
	dir := t.TempDir()
	p := filepath.Join(dir, "doc.md")
	if err := os.WriteFile(p, []byte("Paragraph one with content.\n\nParagraph two with more content."), 0644); err != nil {
		t.Fatal(err)
	}

	first, err := factsFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	second, err := factsFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("expected 2 facts each, got %d / %d", len(first), len(second))
	}
	for i := range first {
		if !first[i].Timestamp.Equal(second[i].Timestamp) {
			t.Errorf("fact %d timestamp differs across reads: %v vs %v", i, first[i].Timestamp, second[i].Timestamp)
		}
		if first[i].Content != second[i].Content {
			t.Errorf("fact %d content differs across reads", i)
		}
	}
}

func TestFactsFromFile_SkipsShortParagraphs(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "doc.md")
	// "ok" is 2 chars; the longer one is >10. Only the longer one should appear.
	if err := os.WriteFile(p, []byte("ok\n\nThis paragraph has enough content."), 0644); err != nil {
		t.Fatal(err)
	}
	facts, err := factsFromFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (short paragraph skipped), got %d", len(facts))
	}
	if facts[0].Content != "[doc] This paragraph has enough content." {
		t.Errorf("unexpected content: %q", facts[0].Content)
	}
	if facts[0].Metadata["source_file"] != p {
		t.Errorf("source_file metadata missing or wrong: %q", facts[0].Metadata["source_file"])
	}
}
