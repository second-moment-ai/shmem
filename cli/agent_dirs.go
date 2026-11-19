package cli

import (
	"os"
	"path/filepath"
	"strings"
)

// claudeConfigDir returns Claude Code's user config directory:
// $CLAUDE_CONFIG_DIR when set (Claude Code's own override), else
// ~/.claude. Everything shmem reads or writes there — user-level hooks,
// the memory note in CLAUDE.md, session transcripts to import — goes
// through this, so a relocated Claude Code config (or a test sandbox)
// is wired and imported consistently.
func claudeConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// claudeJSONPath returns Claude Code's global state file (MCP servers,
// per-project settings): ~/.claude.json by default, or .claude.json inside
// $CLAUDE_CONFIG_DIR when that is set.
func claudeJSONPath() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return filepath.Join(v, ".claude.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude.json")
}

// openCodeConfigDir returns OpenCode's global config directory,
// $XDG_CONFIG_HOME/opencode (default ~/.config/opencode).
func openCodeConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" {
		return filepath.Join(v, "opencode")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "opencode")
}

// geminiConfigDir returns Gemini CLI's user config directory:
// $GEMINI_CLI_HOME/.gemini when set (Gemini CLI's own override), else
// ~/.gemini.
func geminiConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); v != "" {
		return filepath.Join(v, ".gemini")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini")
}
