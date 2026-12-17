package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/second-moment-ai/shmem/internal/caller"
)

// grokConfigDir returns Grok Build's user config directory: $GROK_HOME when
// set (Grok's own override), else ~/.grok.
func grokConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("GROK_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".grok")
}

// grokBuildPresent reports whether Grok Build is installed here: its
// config directory holds something Grok Build itself puts there (the
// binary its installer writes, or what a first run creates). Not any
// ~/.grok or any `grok` on PATH: other tools use both names, and wiring
// one of them would claim an agent that never runs the hooks.
func grokBuildPresent() bool {
	dir := grokConfigDir()
	if dir == "" {
		return false
	}
	for _, name := range []string{filepath.Join("bin", "grok"), "config.toml", "agent_id", "sessions"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// grokHooksFile is shmem's own file in Grok's hooks directory. Grok loads
// every *.json there, so shmem owns this one outright and rewrites it whole.
func grokHooksFile() string {
	return filepath.Join(grokConfigDir(), "hooks", "shmem.json")
}

// wireGrok writes shmem's hooks file, registers the MCP server in
// config.toml, and adds the recall note as a global rule.
func wireGrok(shmemCmd, shmemMCP string) error {
	dir := grokConfigDir()
	if dir == "" {
		return fmt.Errorf("resolve Grok config dir: no home directory")
	}
	if err := writeGrokHooks(shmemCmd); err != nil {
		return err
	}
	if err := wireGrokMCP(shmemMCP); err != nil {
		return err
	}
	rules := filepath.Join(dir, "rules")
	if err := os.MkdirAll(rules, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", rules, err)
	}
	return appendAgentDocSnippet(filepath.Join(rules, "shmem.md"), claudeMDSnippet, "rules/shmem.md")
}

// grokHooks is the content of shmem's Grok hooks file. Grok's hook file has
// Claude Code's shape and sends Claude's snake_case payload keys alongside
// its own, so the same three hook subcommands capture it. There is no
// statusMessage: Grok reports the field as a load error.
func grokHooks(shmemCmd string) map[string]any {
	flags := hookFlags(caller.Grok)
	entry := func(sub string) []any {
		return []any{map[string]any{"hooks": []any{map[string]any{
			"type":    "command",
			"command": shmemCmd + " hook " + sub + flags,
			"timeout": 10,
		}}}}
	}
	return map[string]any{"hooks": map[string]any{
		"UserPromptSubmit": entry("user-message"),
		"PostToolUse":      entry("tool-use"),
		"Stop":             entry("response"),
	}}
}

func writeGrokHooks(shmemCmd string) error {
	path := grokHooksFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	data, _ := json.MarshalIndent(grokHooks(shmemCmd), "", "  ")
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Printf("  wrote %s\n", path)
	return nil
}

// wireGrokMCP registers shmem-mcp under [mcp_servers.shmem] in Grok's
// config.toml. A config with no such table gets one appended as text, which
// keeps the user's comments and layout; an entry of shmem's that has gone
// stale is replaced by rewriting the file.
func wireGrokMCP(shmemMCP string) error {
	dir := grokConfigDir()
	path := filepath.Join(dir, "config.toml")
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var root map[string]any
	if err := toml.Unmarshal(data, &root); err != nil {
		return fmt.Errorf("parse %s: %w\n\nRefusing to overwrite a config.toml that can't be parsed; fix or move it and re-run shmem install.", path, err)
	}
	if root == nil {
		root = map[string]any{}
	}
	want := map[string]any{
		"command": shmemMCP,
		"args":    mcpRootArgs(),
		"env":     map[string]any{"SHMEM_CALLER_AGENT": caller.Grok},
	}
	servers, _ := root["mcp_servers"].(map[string]any)
	current, exists := servers[mcpServerName]
	if exists && (!ownsMCPEntry(current) || jsonEqual(current, want)) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	if !exists {
		if out, ok := appendGrokMCPTable(data, want); ok {
			return os.WriteFile(path, out, 0o600)
		}
	}
	if servers == nil {
		servers = map[string]any{}
		root["mcp_servers"] = servers
	}
	servers[mcpServerName] = want
	out, err := toml.Marshal(root)
	if err != nil {
		return fmt.Errorf("marshal config.toml: %w", err)
	}
	return os.WriteFile(path, out, 0o600)
}

// appendGrokMCPTable returns config with shmem's server table added at the
// end, and whether that is safe: the result must parse and hold the entry.
// It doesn't when the config already spells mcp_servers in a way a later
// [mcp_servers.shmem] header can't extend (an inline table, dotted keys),
// and the caller then rewrites the file from the parsed tree instead.
func appendGrokMCPTable(config []byte, entry map[string]any) ([]byte, bool) {
	block, err := toml.Marshal(map[string]any{"mcp_servers": map[string]any{mcpServerName: entry}})
	if err != nil {
		return nil, false
	}
	// The marshaller opens with a bare [mcp_servers] header, which would
	// define that table a second time in a config that has one.
	text := strings.TrimPrefix(string(block), "[mcp_servers]\n")
	out := string(config)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	if out != "" {
		out += "\n"
	}
	out += text
	var parsed map[string]any
	if toml.Unmarshal([]byte(out), &parsed) != nil {
		return nil, false
	}
	servers, _ := parsed["mcp_servers"].(map[string]any)
	if !jsonEqual(servers[mcpServerName], entry) {
		return nil, false
	}
	return []byte(out), true
}
