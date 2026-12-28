package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
)

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return m
}

func shmemServer(t *testing.T, root map[string]any, key string) map[string]any {
	t.Helper()
	servers, _ := root[key].(map[string]any)
	entry, _ := servers["shmem"].(map[string]any)
	if entry == nil {
		t.Fatalf("no shmem server under %s: %v", key, root[key])
	}
	return entry
}

func TestInstall_RegistersClaudeCodeMCPAtUserScope(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	claudeJSON := filepath.Join(claudeDir, ".claude.json")
	if err := os.WriteFile(claudeJSON, []byte(`{"numStartups": 3, "mcpServers": {"other": {"command": "x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{noImport: true})
	if !strings.Contains(out, "memory tools (MCP)") {
		t.Errorf("the ✓ line should mention the MCP server:\n%s", out)
	}

	root := readJSONFile(t, claudeJSON)
	entry := shmemServer(t, root, "mcpServers")
	if !isShmemMCPCommand(entry["command"].(string)) {
		t.Errorf("shmem entry should run shmem-mcp: %v", entry)
	}
	if env, _ := entry["env"].(map[string]any); env["SHMEM_CALLER_AGENT"] != "claude-code" {
		t.Errorf("caller agent not set: %v", entry)
	}
	if root["numStartups"] != float64(3) || root["mcpServers"].(map[string]any)["other"] == nil {
		t.Errorf("other keys and servers must survive: %v", root)
	}
	skill, _ := os.ReadFile(filepath.Join(claudeDir, "skills", "shmem", "SKILL.md"))
	if !strings.Contains(string(skill), "ask_memory") {
		t.Errorf("the skill should point at the MCP tools:\n%s", skill)
	}
}

func TestInstall_ClaudeCodeMCPThroughTheClaudeCLI(t *testing.T) {
	_, claudeDir, binDir := installSandbox(t)
	argsLog := filepath.Join(t.TempDir(), "args")
	fake := "#!/bin/sh\necho \"$@\" >> " + argsLog + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := `{"mcpServers": {"shmem": {"type": "stdio", "command": "/old/shmem-mcp", "env": {"SHMEM_QA_PROVIDER": "anthropic"}}}}`
	if err := os.WriteFile(filepath.Join(claudeDir, ".claude.json"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	runInstallCaptured(t, installOpts{noImport: true, host: "claude-code"})

	logged, _ := os.ReadFile(argsLog)
	calls := string(logged)
	if !strings.Contains(calls, "mcp remove --scope user shmem") || !strings.Contains(calls, "mcp add-json --scope user shmem") {
		t.Errorf("a stale entry should be replaced through claude mcp:\n%s", calls)
	}
	if !strings.Contains(calls, `"SHMEM_CALLER_AGENT":"claude-code"`) {
		t.Errorf("add-json should carry the caller agent:\n%s", calls)
	}
}

func TestInstall_ClaudeCodeMCPUpToDateIsLeftAlone(t *testing.T) {
	_, claudeDir, binDir := installSandbox(t)
	argsLog := filepath.Join(t.TempDir(), "args")
	fake := "#!/bin/sh\necho \"$@\" >> " + argsLog + "\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	_, shmemMCP := resolveBinaryPaths()
	current, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"shmem": claudeMCPEntry(shmemMCP)}})
	if err := os.WriteFile(filepath.Join(claudeDir, ".claude.json"), current, 0o600); err != nil {
		t.Fatal(err)
	}

	runInstallCaptured(t, installOpts{noImport: true, host: "claude-code"})

	if logged, _ := os.ReadFile(argsLog); strings.Contains(string(logged), "mcp") {
		t.Errorf("an up-to-date entry shouldn't be rewritten:\n%s", logged)
	}
}

func TestInstall_ForeignShmemMCPEntryIsLeftAlone(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	claudeJSON := filepath.Join(claudeDir, ".claude.json")
	hosted := `{"mcpServers": {"shmem": {"type": "http", "url": "https://memory.example.com/mcp"}}}`
	if err := os.WriteFile(claudeJSON, []byte(hosted), 0o600); err != nil {
		t.Fatal(err)
	}

	runInstallCaptured(t, installOpts{noImport: true, host: "claude-code"})

	entry := shmemServer(t, readJSONFile(t, claudeJSON), "mcpServers")
	if entry["url"] != "https://memory.example.com/mcp" || entry["command"] != nil {
		t.Errorf("a shmem entry that doesn't run shmem-mcp is the user's: %v", entry)
	}
}

func TestInstall_RegistersCodexMCP(t *testing.T) {
	installSandbox(t)

	runInstallCaptured(t, installOpts{noImport: true, host: "codex-cli"})

	data, err := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Features   map[string]any `toml:"features"`
		MCPServers map[string]struct {
			Command string            `toml:"command"`
			EnvVars []string          `toml:"env_vars"`
			Env     map[string]string `toml:"env"`
		} `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse config.toml: %v\n%s", err, data)
	}
	s, ok := cfg.MCPServers["shmem"]
	if !ok || !isShmemMCPCommand(s.Command) || s.Env["SHMEM_CALLER_AGENT"] != "codex-cli" {
		t.Errorf("shmem MCP server not registered for Codex:\n%s", data)
	}
	if !strings.Contains(strings.Join(s.EnvVars, " "), "SHMEM_ROOT") {
		t.Errorf("Codex should forward SHMEM_ROOT to shmem-mcp:\n%s", data)
	}
	if cfg.Features["hooks"] != true {
		t.Errorf("the hooks feature flag must survive:\n%s", data)
	}
	note, _ := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), "AGENTS.md"))
	if !strings.Contains(string(note), "ask_memory") {
		t.Errorf("recall note should point at the MCP tools:\n%s", note)
	}
}

func TestInstall_RegistersGeminiMCP(t *testing.T) {
	installSandbox(t)

	runInstallCaptured(t, installOpts{noImport: true, host: "gemini-cli"})

	root := readJSONFile(t, filepath.Join(geminiConfigDir(), "settings.json"))
	entry := shmemServer(t, root, "mcpServers")
	if env, _ := entry["env"].(map[string]any); !isShmemMCPCommand(entry["command"].(string)) || env["SHMEM_CALLER_AGENT"] != "gemini-cli" {
		t.Errorf("shmem MCP server not registered for Gemini: %v", entry)
	}
	if root["hooks"] == nil {
		t.Errorf("capture hooks must survive: %v", root)
	}
}
