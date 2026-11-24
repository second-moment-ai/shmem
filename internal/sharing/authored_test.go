package sharing

import "testing"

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
