package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/agentnote"
)

// appendAgentDocSnippet is the shared helper used to write the
// "## Memory (shmem)" section into Claude Code's CLAUDE.md, Codex's
// AGENTS.md, and Gemini's GEMINI.md. These tests pin down the
// invariants the install flow depends on.

// legacyCLISnippet stands in for the note earlier releases wrote, which
// pointed agents at the shmem CLI.
const legacyCLISnippet = "## Memory (shmem)\n<!-- shmem-memory-snippet: v4-cli -->\n\nRun `shmem ask` at session start.\n"

func TestAppendAgentDocSnippet_CreatesFileWhenMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")

	if err := appendAgentDocSnippet(path, claudeMDSnippet, "AGENTS.md"); err != nil {
		t.Fatalf("append: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), "## Memory (shmem)") {
		t.Errorf("file missing memory section:\n%s", data)
	}
	if !strings.Contains(string(data), "ask_memory") {
		t.Errorf("snippet should reference ask_memory, got:\n%s", data)
	}
}

func TestAppendAgentDocSnippet_PreservesExistingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	pre := "# Project notes\n\nSome existing instructions for the agent.\n"
	if err := os.WriteFile(path, []byte(pre), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := appendAgentDocSnippet(path, claudeMDSnippet, "AGENTS.md"); err != nil {
		t.Fatalf("append: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := string(data)
	if !strings.HasPrefix(got, pre) {
		t.Errorf("pre-existing content was not preserved at the top:\n%s", got)
	}
	if !strings.Contains(got, "## Memory (shmem)") {
		t.Errorf("memory section missing after append:\n%s", got)
	}
}

// Re-running the install must not stack the snippet — same content,
// same mode, no duplication.
func TestAppendAgentDocSnippet_IdempotentSameMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "GEMINI.md")

	for i := 0; i < 3; i++ {
		if err := appendAgentDocSnippet(path, claudeMDSnippet, "GEMINI.md"); err != nil {
			t.Fatalf("append #%d: %v", i, err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	count := strings.Count(string(data), "## Memory (shmem)")
	if count != 1 {
		t.Errorf("memory section appears %d times after 3 inits, want 1:\n%s", count, data)
	}
}

// When the existing snippet was written in one mode (CLI) and the
// install runs in another mode (MCP), the helper replaces the old
// section in place rather than appending a second.
func TestAppendAgentDocSnippet_ReplacesOnModeChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")

	if err := appendAgentDocSnippet(path, legacyCLISnippet, "AGENTS.md"); err != nil {
		t.Fatalf("cli append: %v", err)
	}
	if err := appendAgentDocSnippet(path, claudeMDSnippet, "AGENTS.md"); err != nil {
		t.Fatalf("mcp append: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := string(data)
	if strings.Count(got, "## Memory (shmem)") != 1 {
		t.Errorf("memory section should appear exactly once after mode swap:\n%s", got)
	}
	if strings.Contains(got, "v4-cli") {
		t.Errorf("CLI snippet should have been replaced with MCP version:\n%s", got)
	}
	if !strings.Contains(got, "ask_memory") {
		t.Errorf("MCP snippet should mention ask_memory:\n%s", got)
	}
}

// When a CLAUDE.md (or AGENTS.md, GEMINI.md) on disk has a pre-v2
// shmem memory section — written by an older shmem-init — re-running
// install should detect the missing version marker and replace the
// section with the current one. Otherwise existing users would stay
// on the stale primer indefinitely.
func TestAppendAgentDocSnippet_UpgradesPreV2Content(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CLAUDE.md")

	// Approximate the pre-v2 snippet: has the section heading and
	// CLI shape, but no `<!-- shmem-memory-snippet: ... -->` marker.
	preV2 := `# Project

Other stuff.

## Memory (shmem)

This project uses shmem for long-term memory across sessions.

### Querying past conversations

` + "```" + `bash
shmem ask "What was the last thing we worked on?"
` + "```" + `

## Other section

trailing content.
`
	if err := os.WriteFile(path, []byte(preV2), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := appendAgentDocSnippet(path, claudeMDSnippet, "CLAUDE.md"); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := string(data)

	// Should have exactly one shmem section after the upgrade.
	if c := strings.Count(got, "## Memory (shmem)"); c != 1 {
		t.Errorf("section count = %d after upgrade, want 1:\n%s", c, got)
	}
	// And it should be the current version.
	if !strings.Contains(got, "shmem-memory-snippet: v9-mcp") {
		t.Errorf("v9-mcp marker missing after upgrade:\n%s", got)
	}
	// Pre-existing content outside the shmem section must survive.
	if !strings.Contains(got, "# Project") {
		t.Errorf("pre-section content lost:\n%s", got)
	}
	if !strings.Contains(got, "## Other section") {
		t.Errorf("post-section content lost:\n%s", got)
	}
	if !strings.Contains(got, "trailing content.") {
		t.Errorf("trailing content lost:\n%s", got)
	}
}

// Error messages must use the supplied file label so codex / gemini
// installers don't print "CLAUDE.md" in user-facing errors.
func TestAppendAgentDocSnippet_ErrorMessageUsesFileLabel(t *testing.T) {
	// Force a write error by pointing at a directory we can't open as a file.
	dir := t.TempDir()
	badPath := filepath.Join(dir, "AGENTS.md")
	if err := os.Mkdir(badPath, 0700); err != nil {
		t.Fatalf("seed: %v", err)
	}

	err := appendAgentDocSnippet(badPath, claudeMDSnippet, "AGENTS.md")
	if err == nil {
		t.Fatalf("expected error when path is a directory")
	}
	if !strings.Contains(err.Error(), "AGENTS.md") {
		t.Errorf("error should reference AGENTS.md, got: %v", err)
	}
}

// The recall note is where agents learn to put the usage-reporting question;
// ask_memory only carries the marker it names.
func TestRecallNoteNamesTheUsageReportingMarker(t *testing.T) {
	if !strings.Contains(claudeMDSnippet, agentnote.TelemetryOffer) || !strings.Contains(claudeMDSnippet, "set_telemetry") {
		t.Error("recall note should name the ask_memory marker and set_telemetry")
	}
	if !strings.Contains(claudeSkillDoc, agentnote.TelemetryOffer) || !strings.Contains(claudeSkillDoc, "set_telemetry") {
		t.Error("the skill should name the ask_memory marker and set_telemetry")
	}
}

// Claude Code gets the recall guidance as a user skill, one SKILL.md
// under skills/shmem in its config directory. These tests pin down what
// install writes there and what it does to the note it used to write.

func skillPath(claudeDir string) string {
	return filepath.Join(claudeSkillDir(claudeDir), "SKILL.md")
}

// skillFiles lists every file under skills/ in a Claude config dir,
// relative to it.
func skillFiles(t *testing.T, claudeDir string) []string {
	t.Helper()
	var files []string
	root := filepath.Join(claudeDir, "skills")
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files
}

func TestInstallClaudeSkill_WritesOneFile(t *testing.T) {
	claudeDir := t.TempDir()
	installed, err := installClaudeSkill(claudeDir)
	if err != nil || !installed {
		t.Fatalf("installClaudeSkill = %v, %v", installed, err)
	}
	skill, err := os.ReadFile(skillPath(claudeDir))
	if err != nil || string(skill) != claudeSkillDoc {
		t.Errorf("SKILL.md is not the embedded skill: %v", err)
	}
	if fi, err := os.Stat(skillPath(claudeDir)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("SKILL.md: mode %v, err %v; want 0644", fi.Mode().Perm(), err)
	}
	// A user skill, not a plugin: nothing but the one file.
	if got := skillFiles(t, claudeDir); len(got) != 1 || got[0] != "shmem/SKILL.md" {
		t.Errorf("files under skills/ = %v, want only shmem/SKILL.md", got)
	}
}

// The embedded skill is named shmem and carries the marker install
// recognizes its own file by, with a version to bump beside the text.
func TestEmbeddedSkillCarriesTheMarker(t *testing.T) {
	if !strings.HasPrefix(claudeSkillDoc, "---\nname: shmem\n") {
		t.Errorf("the skill's frontmatter should open by naming it shmem:\n%.80s", claudeSkillDoc)
	}
	installedBy, version := skillMarker(claudeSkillDoc)
	if installedBy != claudeSkillInstalledBy {
		t.Errorf("installed-by = %q, want %q: install would treat its own skill as the user's", installedBy, claudeSkillInstalledBy)
	}
	if version == "" {
		t.Error("the skill's metadata should carry a version")
	}
}

// The marker is read from the metadata block alone, whatever the rest of
// the frontmatter says and however it is written.
func TestSkillMarker(t *testing.T) {
	cases := []struct {
		name, doc         string
		installedBy, vers string
	}{
		{"ours", "---\nname: shmem\ndescription: Anything: even a colon, or \"quotes\".\nmetadata:\n  installed-by: shmem install\n  version: \"3\"\n---\n\nBody.\n", "shmem install", "3"},
		{"metadata first, unquoted, tabs, CRLF", "---\r\nmetadata:\r\n\tversion: 2\r\n\tinstalled-by: 'shmem install'\r\nname: shmem\r\n---\r\n", "shmem install", "2"},
		{"no metadata", "---\nname: shmem\ndescription: Mine.\n---\n", "", ""},
		{"someone else's metadata", "---\nname: shmem\nmetadata:\n  author: alice\n---\n", "", ""},
		{"the words in a description", "---\nname: shmem\ndescription: >\n  installed-by: shmem install\n---\n", "", ""},
		{"the words in the body", "---\nname: shmem\n---\n\nmetadata:\n  installed-by: shmem install\n", "", ""},
		{"a block that ended", "---\nmetadata:\n  version: \"1\"\nname: shmem\n  installed-by: shmem install\n---\n", "", "1"},
		{"no frontmatter", "metadata:\n  installed-by: shmem install\n", "", ""},
		{"empty", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			installedBy, version := skillMarker(c.doc)
			if installedBy != c.installedBy || version != c.vers {
				t.Errorf("skillMarker = %q, %q; want %q, %q", installedBy, version, c.installedBy, c.vers)
			}
		})
	}
}

// A second install finds the file current and doesn't rewrite it, and
// no temp file is left beside it.
func TestInstallClaudeSkill_Idempotent(t *testing.T) {
	claudeDir := t.TempDir()
	if _, err := installClaudeSkill(claudeDir); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(skillPath(claudeDir), old, old); err != nil {
		t.Fatal(err)
	}
	installed, err := installClaudeSkill(claudeDir)
	if err != nil || !installed {
		t.Fatalf("second install = %v, %v", installed, err)
	}
	if fi, err := os.Stat(skillPath(claudeDir)); err != nil || !fi.ModTime().Equal(old) {
		t.Error("SKILL.md was rewritten by an install that changed nothing")
	}
	if got := skillFiles(t, claudeDir); len(got) != 1 {
		t.Errorf("files under skills/ = %v, want one", got)
	}
}

// An earlier release's skill, marked as shmem's, is brought up to the
// current text, whatever its description and version said.
func TestInstallClaudeSkill_Upgrades(t *testing.T) {
	claudeDir := t.TempDir()
	seedFile(t, skillPath(claudeDir), "---\nname: shmem\ndescription: An earlier skill.\nmetadata:\n  installed-by: shmem install\n  version: \"0\"\n---\n\nOld text.\n")

	installed, err := installClaudeSkill(claudeDir)
	if err != nil || !installed {
		t.Fatalf("installClaudeSkill = %v, %v", installed, err)
	}
	if skill, _ := os.ReadFile(skillPath(claudeDir)); string(skill) != claudeSkillDoc {
		t.Errorf("SKILL.md was not brought up to date:\n%.120s", skill)
	}
}

// A skills/shmem directory with no skill in it is free to use, and what
// else it holds stays.
func TestInstallClaudeSkill_UsesAnEmptyDirectory(t *testing.T) {
	claudeDir := t.TempDir()
	other := filepath.Join(claudeSkillDir(claudeDir), "notes.txt")
	seedFile(t, other, "kept")
	if installed, err := installClaudeSkill(claudeDir); err != nil || !installed {
		t.Fatalf("installClaudeSkill = %v, %v", installed, err)
	}
	if got, _ := os.ReadFile(other); string(got) != "kept" {
		t.Errorf("a file beside the skill was changed: %q", got)
	}
}

// A skills/shmem that shmem didn't write is the user's: install leaves
// every file in it as it was and adds none.
func TestInstallClaudeSkill_LeavesAForeignSkillAlone(t *testing.T) {
	cases := []struct {
		name, file, content string
	}{
		{"a skill with no marker", "SKILL.md", "---\nname: shmem\ndescription: My own notes on shmem.\n---\n"},
		{"a skill marked by someone else", "SKILL.md", "---\nname: shmem\nmetadata:\n  installed-by: alice\n---\n"},
		{"a skill with no frontmatter", "SKILL.md", "Notes on shmem.\n"},
		{"a plugin", ".claude-plugin/plugin.json", `{"name": "shmem", "version": "2.0.0"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claudeDir := t.TempDir()
			path := filepath.Join(claudeSkillDir(claudeDir), filepath.FromSlash(c.file))
			seedFile(t, path, c.content)

			installed, err := installClaudeSkill(claudeDir)
			if err != nil || installed {
				t.Fatalf("installClaudeSkill = %v, %v; want it left alone", installed, err)
			}
			if got, _ := os.ReadFile(path); string(got) != c.content {
				t.Errorf("%s was changed:\n%s", c.file, got)
			}
			if got := skillFiles(t, claudeDir); len(got) != 1 {
				t.Errorf("install added files to a skill that isn't shmem's: %v", got)
			}
		})
	}
	t.Run("a file in the way", func(t *testing.T) {
		claudeDir := t.TempDir()
		seedFile(t, claudeSkillDir(claudeDir), "not a directory")
		if installed, err := installClaudeSkill(claudeDir); err != nil || installed {
			t.Fatalf("installClaudeSkill = %v, %v; want it left alone", installed, err)
		}
	})
}

func seedFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// With the skill in place, the note earlier installs wrote to CLAUDE.md
// comes out, and everything around it stays as it was.
func TestWireClaudeCode_RemovesTheRecallNote(t *testing.T) {
	const before = "# My notes\n\nAlways run the linter.\n"
	const after = "## Style\n\nTabs, not spaces.\n"
	cases := []struct {
		name, seed, want string
	}{
		{"current note at the end", before + "\n" + claudeMDSnippet, before},
		{"legacy note at the end", before + "\n" + legacyCLISnippet, before},
		{"current note in the middle", before + "\n" + claudeMDSnippet + "\n" + after, before + "\n" + after},
		{"legacy note in the middle", before + "\n" + legacyCLISnippet + "\n" + after, before + "\n" + after},
		{"note at the top", legacyCLISnippet + "\n" + after, after},
		{"only the note", claudeMDSnippet, ""},
		{"no note", before + "\n" + after, before + "\n" + after},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, claudeDir, _ := installSandbox(t)
			notePath := filepath.Join(claudeDir, "CLAUDE.md")
			seedFile(t, notePath, c.seed)

			if err := wireClaudeCode("shmem", "shmem-mcp"); err != nil {
				t.Fatalf("wireClaudeCode: %v", err)
			}
			got, err := os.ReadFile(notePath)
			if err != nil {
				t.Fatalf("CLAUDE.md should still exist: %v", err)
			}
			if string(got) != c.want {
				t.Errorf("CLAUDE.md after install:\n%q\nwant:\n%q", got, c.want)
			}
			if !fileExistsAt(skillPath(claudeDir)) {
				t.Error("the skill was not installed")
			}
		})
	}
}

// Install neither creates a CLAUDE.md nor leaves one behind for a
// machine that never had it.
func TestWireClaudeCode_WritesNoCLAUDEmd(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	if err := wireClaudeCode("shmem", "shmem-mcp"); err != nil {
		t.Fatalf("wireClaudeCode: %v", err)
	}
	if fileExistsAt(filepath.Join(claudeDir, "CLAUDE.md")) {
		t.Error("install created a CLAUDE.md")
	}
}

// Where skills/shmem is the user's own, the skill stays out and the
// note is what carries the recall guidance, kept current as before.
func TestWireClaudeCode_KeepsTheRecallNoteBesideAForeignSkill(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	own := filepath.Join(claudeSkillDir(claudeDir), "SKILL.md")
	const ownSkill = "---\nname: shmem\ndescription: My own notes on shmem.\n---\n"
	seedFile(t, own, ownSkill)
	notePath := filepath.Join(claudeDir, "CLAUDE.md")
	seedFile(t, notePath, "# My notes\n\n"+legacyCLISnippet)

	if err := wireClaudeCode("shmem", "shmem-mcp"); err != nil {
		t.Fatalf("wireClaudeCode: %v", err)
	}
	if got, _ := os.ReadFile(own); string(got) != ownSkill {
		t.Errorf("the user's skill was changed:\n%s", got)
	}
	note, _ := os.ReadFile(notePath)
	got := string(note)
	if !strings.HasPrefix(got, "# My notes\n") || strings.Count(got, "## Memory (shmem)") != 1 ||
		!strings.Contains(got, "shmem-memory-snippet: v9-mcp") || strings.Contains(got, "v4-cli") {
		t.Errorf("the recall note should be kept and current:\n%s", got)
	}
}

func TestRemoveAgentDocSnippet_MissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	if err := removeAgentDocSnippet(path); err != nil {
		t.Fatalf("removeAgentDocSnippet: %v", err)
	}
	if fileExistsAt(path) {
		t.Error("a missing file was created")
	}
}
