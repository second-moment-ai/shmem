package cli

import (
	"fmt"
	"path/filepath"
)

// Google Antigravity (the `agy` CLI, the desktop app and the IDE) reads its
// user-level configuration from ~/.gemini/config/: hooks from hooks.json and
// MCP servers from mcp_config.json. Its global rules include
// ~/.gemini/AGENTS.md, which every Antigravity surface loads. These paths
// are Antigravity's own, distinct from Gemini CLI's ~/.gemini/settings.json,
// and Antigravity never reads hooks from that file.

// antigravityHookName is the key shmem owns in hooks.json. Antigravity's
// hooks file maps a hook name to its events, so each tool keeps its own
// entry and a re-install replaces shmem's wholesale without touching others.
const antigravityHookName = "shmem"

// antigravityGeminiDir is ~/.gemini, Antigravity's root. Unlike Gemini CLI,
// Antigravity documents no override for it.
func antigravityGeminiDir() string {
	return homePath(".gemini")
}

// antigravityConfigDir is ~/.gemini/config.
func antigravityConfigDir() string {
	dir := antigravityGeminiDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "config")
}

// antigravityPresent reports whether Antigravity is installed: the agy CLI
// on PATH, or the state directory the CLI, app or IDE leaves behind.
func antigravityPresent() bool {
	if onPath("agy") {
		return true
	}
	dir := antigravityGeminiDir()
	if dir == "" {
		return false
	}
	for _, sub := range []string{"antigravity-cli", "antigravity", "config"} {
		if dirExists(filepath.Join(dir, sub)) {
			return true
		}
	}
	return false
}

// wireAntigravity installs the capture hook, registers the MCP server and
// adds the recall note to ~/.gemini/AGENTS.md.
func wireAntigravity(shmemCmd, shmemMCP string) error {
	dir := antigravityConfigDir()
	if dir == "" {
		return fmt.Errorf("resolve Antigravity config dir: no home directory")
	}
	if err := writeAntigravityHooks(shmemCmd); err != nil {
		return err
	}
	if err := wireAntigravityMCP(shmemMCP); err != nil {
		return err
	}
	return appendAgentDocSnippet(filepath.Join(antigravityGeminiDir(), "AGENTS.md"), claudeMDSnippet, "AGENTS.md")
}

// writeAntigravityHooks merges shmem's entry into ~/.gemini/config/hooks.json.
// Idempotent.
func writeAntigravityHooks(shmemCmd string) error {
	path := filepath.Join(antigravityConfigDir(), "hooks.json")
	root, err := readJSONObject(path)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a hooks.json that can't be parsed; fix or move it and re-run shmem install.", path, err)
	}
	return writeJSONObject(path, mergeAntigravityHooks(root, shmemCmd, "antigravity"))
}

// mergeAntigravityHooks sets shmem's named entry in an Antigravity hooks.json,
// preserving every other entry.
//
// Antigravity has no prompt-submit or after-agent event, so one Stop hook
// captures both sides of each turn: the prompt and the reply are read from
// the conversation transcript the payload points at (see
// newHookAntigravityStopCmd). Timeouts are in seconds.
func mergeAntigravityHooks(existing map[string]any, shmemCmd, callerAgent string) map[string]any {
	if existing == nil {
		existing = map[string]any{}
	}
	existing[antigravityHookName] = map[string]any{
		"enabled": true,
		"Stop": []any{
			map[string]any{
				"type":    "command",
				"command": shmemCmd + " hook antigravity-stop" + hookFlags(callerAgent),
				"timeout": 10,
			},
		},
	}
	return existing
}

// wireAntigravityMCP registers shmem-mcp in ~/.gemini/config/mcp_config.json.
func wireAntigravityMCP(shmemMCP string) error {
	path := filepath.Join(antigravityConfigDir(), "mcp_config.json")
	root, err := readJSONObject(path)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite an mcp_config.json that can't be parsed; fix or move it and re-run shmem install.", path, err)
	}
	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if !ownsMCPEntry(servers[mcpServerName]) {
		return nil
	}
	servers[mcpServerName] = map[string]any{
		"command": shmemMCP,
		"args":    mcpRootArgs(),
		"env":     map[string]any{"SHMEM_CALLER_AGENT": "antigravity"},
	}
	root["mcpServers"] = servers
	return writeJSONObject(path, root)
}
