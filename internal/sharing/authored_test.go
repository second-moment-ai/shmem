package sharing

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestCollapseToolKeepsAuthoredText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"commit message in a heredoc",
			"[Bash] git commit -m \"$(cat <<'EOF'\nAdd EmbeddingIndex for dense retrieval\n\n- Disabled by default\nEOF\n)\"\n[main fdf1dfb] Add EmbeddingIndex\n 6 files changed",
			"[Bash] git commit -m \"$(cat <<'EOF'\nAdd EmbeddingIndex for dense retrieval\n\n- Disabled by default\n" + ToolOutputOmitted},
		{"PR body",
			"[Bash] gh pr create --title \"Batch API\" --body \"$(cat <<'EOF'\n## Summary\n- Adds batch mode\nEOF\n)\"\nhttps://github.com/acme/app/pull/19",
			"[Bash] gh pr create --title \"Batch API\" --body \"$(cat <<'EOF'\n## Summary\n- Adds batch mode\n" + ToolOutputOmitted},
		{"comment file written with cat",
			"[Bash] cat > /tmp/c126.md <<'EOF'\nStep 1 shipped in #127.\nEOF\ngh issue close 126 --comment \"$(cat /tmp/c126.md)\"\n✓ Closed issue",
			"[Bash] cat > /tmp/c126.md <<'EOF'\nStep 1 shipped in #127.\n" + ToolOutputOmitted},
		{"a script stays collapsed",
			"[Bash] python3 - <<'EOF'\nimport json\nprint(1)\nEOF\n1",
			"[Bash] python3 - <<'EOF'\n" + ToolOutputOmitted},
		{"no terminator: can't tell body from output",
			"[Bash] git commit -F - <<EOF\nmessage\n[main abc] message",
			"[Bash] git commit -F - <<EOF\n" + ToolOutputOmitted},
		{"commit message quoted over several lines",
			"[Bash] git commit -m \"Retry the upload once\n\nThe first attempt can time out \\\"mid-batch\\\".\n- Back off 2s\" && git push\n[main abc1234] Retry the upload once\n 2 files changed",
			"[Bash] git commit -m \"Retry the upload once\nThe first attempt can time out \\\"mid-batch\\\".\n- Back off 2s\n" + ToolOutputOmitted},
		{"PR body quoted over several lines, nothing after",
			"[Bash] gh pr create --title \"Batch API\" --body \"## Summary\n- Adds batch mode\"",
			"[Bash] gh pr create --title \"Batch API\" --body \"## Summary\n- Adds batch mode"},
		{"a quoted message that never closes stays collapsed",
			"[Bash] git commit -m \"Subject\nbody line\n[main abc] Subject",
			"[Bash] git commit -m \"Subject\n" + ToolOutputOmitted},
		{"a multi-line quoted script stays collapsed",
			"[Bash] python3 -c \"import json\nprint(1)\"\n1",
			"[Bash] python3 -c \"import json\n" + ToolOutputOmitted},
		{"a Markdown file written",
			"[Write] /home/user/app/AGENTS.md\n# AGENTS.md\n\nThe canonical guide is CLAUDE.md.",
			"[Write] /home/user/app/AGENTS.md\n# AGENTS.md\n\nThe canonical guide is CLAUDE.md."},
		{"an older capture's JSON",
			`[Write] /home/user/app/NOTES.md` + "\n" + `{"type":"create","filePath":"/home/user/app/NOTES.md","content":"Use the v2 pin."}`,
			"[Write] /home/user/app/NOTES.md\nUse the v2 pin."},
		{"code written stays collapsed",
			"[Write] /home/user/app/main.go\npackage main",
			"[Write] /home/user/app/main.go\n" + ToolOutputOmitted},
	} {
		if got := CollapseTool(tc.in); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	if !Bare("[Bash] ls\n"+ToolOutputOmitted) || Bare("[Write] /x/a.md\nhello") {
		t.Error("Bare should tell a call alone from one carrying text")
	}
}

func TestCollapseToolMoreForms(t *testing.T) {
	// The heredoc before the redirect, and .adoc.
	in := "[Bash] cat <<'EOF' > notes.adoc\n= Notes\nKeep the v2 pin.\nEOF\n"
	if got, want := CollapseTool(in), "[Bash] cat <<'EOF' > notes.adoc\n= Notes\nKeep the v2 pin."; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// AuthoredLen covers the call line and the kept text.
	commit := "[Bash] git commit -m \"$(cat <<'EOF'\nA message\nEOF\n)\"\n[main abc] A message"
	if n := AuthoredLen(commit); n != len("[Bash] git commit -m \"$(cat <<'EOF'")+1+len("A message") {
		t.Errorf("AuthoredLen = %d", n)
	}
}

// A stand-in already holds a call as shipped; collapsing it again keeps
// its authored text.
func TestShipContentDoesNotCollapseStandInsAgain(t *testing.T) {
	stand := types.Fact{Source: types.SourceTool, Content: "[Bash] git commit -m \"$(cat <<'EOF'\nA [client] fix\n" + ToolOutputOmitted,
		Metadata: map[string]string{"redacted_by": "share-redaction"}}
	if got := (Publisher{CollapseTools: true}).ShipContent(stand); got != stand.Content {
		t.Errorf("a stand-in was collapsed again: %q", got)
	}
}
