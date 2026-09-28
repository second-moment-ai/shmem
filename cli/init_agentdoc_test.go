package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// appendAgentDocSnippet is the shared helper used to write the
// "## Memory (shmem)" section into Claude Code's CLAUDE.md, Codex's
// AGENTS.md, and Gemini's GEMINI.md. These tests pin down the
// invariants the install flow depends on.

func TestAppendAgentDocSnippet_CreatesFileWhenMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")

	if err := appendAgentDocSnippet(path, claudeMDSnippetCLI, "AGENTS.md"); err != nil {
		t.Fatalf("append: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), "## Memory (shmem)") {
		t.Errorf("file missing memory section:\n%s", data)
	}
	if !strings.Contains(string(data), "shmem ask") {
		t.Errorf("CLI snippet should reference shmem ask, got:\n%s", data)
	}
}

func TestAppendAgentDocSnippet_PreservesExistingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	pre := "# Project notes\n\nSome existing instructions for the agent.\n"
	if err := os.WriteFile(path, []byte(pre), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := appendAgentDocSnippet(path, claudeMDSnippetCLI, "AGENTS.md"); err != nil {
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
		if err := appendAgentDocSnippet(path, claudeMDSnippetCLI, "GEMINI.md"); err != nil {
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

	if err := appendAgentDocSnippet(path, claudeMDSnippetCLI, "AGENTS.md"); err != nil {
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
	if strings.Contains(got, "shmem CLI directly via Bash") {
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

	if err := appendAgentDocSnippet(path, claudeMDSnippetCLI, "CLAUDE.md"); err != nil {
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
	// And it should be the v4-cli version.
	if !strings.Contains(got, "shmem-memory-snippet: v4-cli") {
		t.Errorf("v4-cli marker missing after upgrade:\n%s", got)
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

	err := appendAgentDocSnippet(badPath, claudeMDSnippetCLI, "AGENTS.md")
	if err == nil {
		t.Fatalf("expected error when path is a directory")
	}
	if !strings.Contains(err.Error(), "AGENTS.md") {
		t.Errorf("error should reference AGENTS.md, got: %v", err)
	}
}

// runInitCodex writes ~/.codex/AGENTS.md with the shmem memory section
// alongside hooks.json. This is the read-loop primer for Codex sessions.
func TestRunInitCodex_WritesAgentsMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if err := runInitCodexGlobal(); err != nil {
		t.Fatalf("runInitCodex: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md"))
	if err != nil {
		t.Fatalf("AGENTS.md not written: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "## Memory (shmem)") {
		t.Errorf("AGENTS.md missing memory section:\n%s", got)
	}
	if !strings.Contains(got, "shmem ask") {
		t.Errorf("AGENTS.md should reference shmem ask (CLI mode):\n%s", got)
	}
}

// Re-running --codex must not stack the AGENTS.md snippet.
func TestRunInitCodex_IsIdempotentOnAgentsMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	for i := 0; i < 2; i++ {
		if err := runInitCodexGlobal(); err != nil {
			t.Fatalf("runInitCodex #%d: %v", i, err)
		}
	}

	data, err := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	count := strings.Count(string(data), "## Memory (shmem)")
	if count != 1 {
		t.Errorf("AGENTS.md has %d memory sections after 2 inits, want 1", count)
	}
}

// runInitCodex must preserve any existing AGENTS.md content the user
// (or another tool) has put there.
func TestRunInitCodex_PreservesExistingAgentsMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	pre := "# My agent rules\n\nAlways use tabs.\n"
	agentsPath := filepath.Join(codexDir, "AGENTS.md")
	if err := os.WriteFile(agentsPath, []byte(pre), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := runInitCodexGlobal(); err != nil {
		t.Fatalf("runInitCodex: %v", err)
	}
	data, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := string(data)
	if !strings.HasPrefix(got, pre) {
		t.Errorf("existing AGENTS.md content not preserved at top:\n%s", got)
	}
	if !strings.Contains(got, "## Memory (shmem)") {
		t.Errorf("memory section missing after init:\n%s", got)
	}
}

func TestRunInitGemini_WritesGeminiMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if err := runInitGeminiGlobal(); err != nil {
		t.Fatalf("runInitGemini: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(home, ".gemini", "GEMINI.md"))
	if err != nil {
		t.Fatalf("GEMINI.md not written: %v", err)
	}
	got := string(data)
	if !strings.Contains(got, "## Memory (shmem)") {
		t.Errorf("GEMINI.md missing memory section:\n%s", got)
	}
	if !strings.Contains(got, "shmem ask") {
		t.Errorf("GEMINI.md should reference shmem ask (CLI mode):\n%s", got)
	}
}

func TestRunInitGemini_IsIdempotentOnGeminiMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	for i := 0; i < 2; i++ {
		if err := runInitGeminiGlobal(); err != nil {
			t.Fatalf("runInitGemini #%d: %v", i, err)
		}
	}

	data, err := os.ReadFile(filepath.Join(home, ".gemini", "GEMINI.md"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	count := strings.Count(string(data), "## Memory (shmem)")
	if count != 1 {
		t.Errorf("GEMINI.md has %d memory sections after 2 inits, want 1", count)
	}
}
