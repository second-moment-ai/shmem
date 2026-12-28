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
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/projects"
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
//
// Every shmem command checks for new agents, so a binary that isn't GitHub's
// is remembered and not run again until it changes.
func copilotPresent() bool {
	if dirExists(copilotConfigDir()) {
		return true
	}
	bin, err := exec.LookPath("copilot")
	if err != nil {
		return false
	}
	fi, err := os.Stat(bin)
	if err != nil {
		return false
	}
	id := fmt.Sprintf("%s %d %d", bin, fi.Size(), fi.ModTime().UnixNano())
	seen := filepath.Join(projects.GetShmemRoot(), "not-github-copilot")
	if data, err := os.ReadFile(seen); err == nil && string(data) == id {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err == nil && strings.Contains(string(out), "GitHub Copilot") {
		return true
	}
	_ = os.WriteFile(seen, []byte(id), 0o600)
	return false
}

// copilotKeyNote says which API keys set in the shell shmem's memory tools
// won't see under Copilot CLI, or "". Copilot CLI passes MCP servers its
// environment without these two, and an "env" entry can't bring them back:
// "${ANTHROPIC_API_KEY}" arrives as that text, which shmem would take for a
// key.
func copilotKeyNote() string {
	var hidden []string
	for _, k := range []struct{ name, own string }{
		{"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY"},
		{"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY"},
	} {
		if os.Getenv(k.name) != "" && os.Getenv(k.own) == "" && !fileMentions(config.EnvFilePath(), k.name+"=") {
			hidden = append(hidden, k.name)
		}
	}
	if len(hidden) == 0 {
		return ""
	}
	return fmt.Sprintf("Copilot CLI doesn't pass %s to memory tools. To answer with it there, add it to %s.",
		strings.Join(hidden, " or "), tildePath(config.EnvFilePath()))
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
