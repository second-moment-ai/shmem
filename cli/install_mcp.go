package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

// mcpServerName is the name shmem's MCP server is registered under in each
// agent's user config. An entry by that name is shmem's to replace only when
// it runs shmem-mcp; anything else there (a hosted URL, a wrapper script)
// was put there on purpose and is left alone.
const mcpServerName = "shmem"

// codexMCPEnvVars are the variables Codex forwards to shmem-mcp. Codex starts
// MCP servers with a minimal environment, unlike Claude Code and Gemini CLI,
// which pass their own; these are what shmem-mcp reads from it. The agent
// CLIs' own config and sign-in variables are among them because shmem-mcp
// may answer through `codex exec` or `claude -p`, which without them look
// for a sign-in in the wrong place.
var codexMCPEnvVars = []string{
	"SHMEM_ROOT",
	"CODEX_HOME", "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN",
	"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY",
	"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
	"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY",
	"OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
}

// isShmemMCPCommand reports whether an MCP server's command is shmem-mcp.
func isShmemMCPCommand(cmd string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(cmd)), ".exe") == "shmem-mcp"
}

// ownsMCPEntry reports whether shmem may write its server entry over entry:
// there is none yet, or the one there runs shmem-mcp.
func ownsMCPEntry(entry any) bool {
	if entry == nil {
		return true
	}
	m, ok := entry.(map[string]any)
	if !ok {
		return false
	}
	cmd, _ := m["command"].(string)
	return isShmemMCPCommand(cmd)
}

// claudeMCPEntry is shmem's user-scope server entry in ~/.claude.json.
func claudeMCPEntry(shmemMCP string) map[string]any {
	return map[string]any{
		"type":    "stdio",
		"command": shmemMCP,
		"args":    mcpRootArgs(),
		"env":     map[string]any{"SHMEM_CALLER_AGENT": "claude-code"},
	}
}

// wireClaudeCodeMCP registers shmem-mcp at user scope, so every Claude Code
// session, in any directory, has the memory tools. With the claude CLI on
// PATH it goes through `claude mcp`, which coordinates with running sessions
// that rewrite ~/.claude.json; without it, the entry is merged into the file
// directly.
func wireClaudeCodeMCP(shmemMCP string) error {
	path := claudeJSONPath()
	if path == "" {
		return fmt.Errorf("resolve Claude Code's .claude.json: no home directory")
	}
	root, err := readJSONObject(path)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a .claude.json that can't be parsed; fix or move it and re-run shmem install.", path, err)
	}
	servers, _ := root["mcpServers"].(map[string]any)
	current := servers[mcpServerName]
	want := claudeMCPEntry(shmemMCP)
	if !ownsMCPEntry(current) || jsonEqual(current, want) {
		return nil
	}

	if claudeBin, err := exec.LookPath("claude"); err == nil {
		data, _ := json.Marshal(want)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if current != nil {
			_ = exec.CommandContext(ctx, claudeBin, "mcp", "remove", "--scope", "user", mcpServerName).Run()
		}
		out, err := exec.CommandContext(ctx, claudeBin, "mcp", "add-json", "--scope", "user", mcpServerName, string(data)).CombinedOutput()
		if err != nil {
			return fmt.Errorf("claude mcp add-json: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	if servers == nil {
		servers = map[string]any{}
	}
	servers[mcpServerName] = want
	root["mcpServers"] = servers
	return writeJSONObject(path, root)
}

// wireCodexMCP registers shmem-mcp in ~/.codex/config.toml.
func wireCodexMCP(shmemMCP string) error {
	dir, err := codexHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "config.toml")
	var root map[string]any
	if data, err := os.ReadFile(path); err == nil {
		if err := toml.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse %s: %w\n\nRefusing to overwrite a config.toml that can't be parsed; fix or move it and re-run shmem install.", path, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if root == nil {
		root = map[string]any{}
	}
	servers, _ := root["mcp_servers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if !ownsMCPEntry(servers[mcpServerName]) {
		return nil
	}
	servers[mcpServerName] = map[string]any{
		"command":  shmemMCP,
		"args":     mcpRootArgs(),
		"env_vars": codexMCPEnvVars,
		"env":      map[string]any{"SHMEM_CALLER_AGENT": "codex-cli"},
	}
	root["mcp_servers"] = servers
	out, err := toml.Marshal(root)
	if err != nil {
		return fmt.Errorf("marshal config.toml: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return os.WriteFile(path, out, 0o600)
}

// wireGeminiMCP registers shmem-mcp in ~/.gemini/settings.json.
func wireGeminiMCP(shmemMCP string) error {
	path := filepath.Join(geminiConfigDir(), "settings.json")
	root, err := readJSONObject(path)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a settings.json that can't be parsed; fix or move it and re-run shmem install.", path, err)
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
		"env":     map[string]any{"SHMEM_CALLER_AGENT": "gemini-cli"},
	}
	root["mcpServers"] = servers
	return writeJSONObject(path, root)
}

// readJSONObject reads a JSON object from path; a missing file is an empty
// object.
func readJSONObject(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	root := map[string]any{}
	if len(strings.TrimSpace(string(data))) == 0 {
		return root, nil
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	return root, nil
}

// writeJSONObject writes root to path through a temp file and a rename, so
// an agent reading the file never sees half of it.
func writeJSONObject(path string, root map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// jsonEqual compares two decoded JSON values by their encoding.
func jsonEqual(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}
