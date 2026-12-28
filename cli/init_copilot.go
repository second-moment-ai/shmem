package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/caller"
)

// GitHub Copilot CLI keeps its user configuration in ~/.copilot: every
// hooks/*.json file is loaded, mcp-config.json names the MCP servers, and
// copilot-instructions.md is read into every session.

// copilotConfigDir is $COPILOT_HOME (Copilot CLI's own override), else
// ~/.copilot.
func copilotConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("COPILOT_HOME")); v != "" {
		return v
	}
	return homePath(".copilot")
}

func copilotHooksPath() string {
	dir := copilotConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "hooks", "shmem.json")
}

// copilotPresent reports whether GitHub Copilot CLI is installed: the
// directory it creates on its first run, or a `copilot` on PATH that says it
// is GitHub's. AWS Copilot CLI installs a binary of the same name.
func copilotPresent() bool {
	if dirExists(copilotConfigDir()) {
		return true
	}
	bin, err := exec.LookPath("copilot")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	return err == nil && strings.Contains(string(out), "GitHub Copilot")
}

// wireCopilot installs the capture hooks, registers the MCP server and adds
// the recall note to copilot-instructions.md.
func wireCopilot(shmemCmd, shmemMCP string) error {
	dir := copilotConfigDir()
	if dir == "" {
		return fmt.Errorf("resolve Copilot CLI config dir: no home directory")
	}
	// shmem has a hooks file to itself, so there is nothing to merge.
	if err := writeJSONObject(copilotHooksPath(), copilotHooks(shmemCmd)); err != nil {
		return err
	}
	if err := wireCopilotMCP(shmemMCP); err != nil {
		return err
	}
	return appendAgentDocSnippet(filepath.Join(dir, "copilot-instructions.md"), claudeMDSnippet, "copilot-instructions.md")
}

// copilotHooks is shmem's hooks file. The event names are the PascalCase
// ones, which make Copilot CLI send snake_case fields and Claude Code's names
// for its built-in tools. `shmem hook copilot` handles every event.
func copilotHooks(shmemCmd string) map[string]any {
	hooks := map[string]any{}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"} {
		hooks[event] = []any{map[string]any{
			"type":       "command",
			"command":    shmemCmd + " hook copilot" + hookFlags(caller.Copilot),
			"timeoutSec": 15,
		}}
	}
	return map[string]any{"version": 1, "hooks": hooks}
}

// wireCopilotMCP registers shmem-mcp in mcp-config.json.
func wireCopilotMCP(shmemMCP string) error {
	path := filepath.Join(copilotConfigDir(), "mcp-config.json")
	root, err := readJSONObject(path)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite an mcp-config.json that can't be parsed; fix or move it and re-run shmem install.", path, err)
	}
	servers, _ := root["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if !ownsMCPEntry(servers[mcpServerName]) {
		return nil
	}
	servers[mcpServerName] = map[string]any{
		"type":    "local",
		"command": shmemMCP,
		"args":    mcpRootArgs(),
		"env":     map[string]any{"SHMEM_CALLER_AGENT": caller.Copilot},
		"tools":   []any{"*"},
	}
	root["mcpServers"] = servers
	return writeJSONObject(path, root)
}
