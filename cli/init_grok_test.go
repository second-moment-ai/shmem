package cli

import (
	"encoding/json"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
)

func grokTestHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GROK_HOME", dir)
	t.Setenv("SHMEM_ROOT", "")
	return dir
}

func readGrokConfig(t *testing.T, dir string) (string, map[string]any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	var root map[string]any
	if err := toml.Unmarshal(data, &root); err != nil {
		t.Fatalf("config.toml no longer parses: %v\n%s", err, data)
	}
	return string(data), root
}

func TestWireGrok_WritesHooksMCPAndRule(t *testing.T) {
	dir := grokTestHome(t)
	if err := quietly(func() error { return wireGrok("shmem", "shmem-mcp") }); err != nil {
		t.Fatalf("wireGrok: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "hooks", "shmem.json"))
	if err != nil {
		t.Fatalf("read hooks file: %v", err)
	}
	var file struct {
		Hooks map[string][]struct {
			Hooks []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("hooks file is not JSON: %v", err)
	}
	for event, sub := range map[string]string{"UserPromptSubmit": "user-message", "PostToolUse": "tool-use", "Stop": "response"} {
		groups := file.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s: want one hook, got %+v", event, groups)
		}
		h := groups[0].Hooks[0]
		if want := "shmem hook " + sub + " --caller-agent grok"; h["command"] != want {
			t.Errorf("%s command = %q, want %q", event, h["command"], want)
		}
		// Grok reports statusMessage as a hook load error on every start.
		if _, ok := h["statusMessage"]; ok {
			t.Errorf("%s hook carries statusMessage, which Grok rejects", event)
		}
	}

	_, root := readGrokConfig(t, dir)
	entry, _ := root["mcp_servers"].(map[string]any)["shmem"].(map[string]any)
	if entry["command"] != "shmem-mcp" {
		t.Errorf("mcp_servers.shmem.command = %v, want shmem-mcp", entry["command"])
	}
	if env, _ := entry["env"].(map[string]any); env["SHMEM_CALLER_AGENT"] != "grok" {
		t.Errorf("mcp_servers.shmem.env = %v, want SHMEM_CALLER_AGENT=grok", entry["env"])
	}

	rule, err := os.ReadFile(filepath.Join(dir, "rules", "shmem.md"))
	if err != nil || !strings.Contains(string(rule), "## Memory (shmem)") {
		t.Errorf("rules/shmem.md missing the memory section (err %v)", err)
	}
}

// Adding the server to an existing config appends a table and leaves the
// rest of the file, comments included, as the user wrote it.
func TestWireGrokMCP_AppendKeepsExistingConfig(t *testing.T) {
	dir := grokTestHome(t)
	before := "# my settings\n[cli]\ninstaller = \"internal\"   # keep me\n\n[mcp_servers.other]\ncommand = \"other-mcp\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wireGrokMCP("shmem-mcp"); err != nil {
		t.Fatalf("wireGrokMCP: %v", err)
	}
	text, root := readGrokConfig(t, dir)
	if !strings.HasPrefix(text, before) {
		t.Errorf("existing config was rewritten:\n%s", text)
	}
	servers, _ := root["mcp_servers"].(map[string]any)
	if servers["other"] == nil || servers["shmem"] == nil {
		t.Errorf("want both servers, got %v", servers)
	}

	// A second run changes nothing.
	if err := wireGrokMCP("shmem-mcp"); err != nil {
		t.Fatalf("second wireGrokMCP: %v", err)
	}
	if again, _ := readGrokConfig(t, dir); again != text {
		t.Errorf("second run rewrote config.toml:\n%s", again)
	}
}

// An entry named shmem that doesn't run shmem-mcp (a hosted URL, a wrapper)
// was put there on purpose and stays.
func TestWireGrokMCP_LeavesForeignEntryAlone(t *testing.T) {
	dir := grokTestHome(t)
	before := "[mcp_servers.shmem]\nurl = \"https://example.com/mcp\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wireGrokMCP("shmem-mcp"); err != nil {
		t.Fatalf("wireGrokMCP: %v", err)
	}
	if text, _ := readGrokConfig(t, dir); text != before {
		t.Errorf("foreign entry was changed:\n%s", text)
	}
}

// shmem's own entry that has gone stale (a moved binary) is replaced.
func TestWireGrokMCP_ReplacesStaleOwnEntry(t *testing.T) {
	dir := grokTestHome(t)
	before := "[mcp_servers.shmem]\ncommand = \"/old/place/shmem-mcp\"\n"
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wireGrokMCP("/new/place/shmem-mcp"); err != nil {
		t.Fatalf("wireGrokMCP: %v", err)
	}
	_, root := readGrokConfig(t, dir)
	entry, _ := root["mcp_servers"].(map[string]any)["shmem"].(map[string]any)
	if entry["command"] != "/new/place/shmem-mcp" {
		t.Errorf("command = %v, want the new path", entry["command"])
	}
}

func TestWireGrokMCP_RefusesUnparseableConfig(t *testing.T) {
	dir := grokTestHome(t)
	before := "[mcp_servers\nbroken"
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wireGrokMCP("shmem-mcp"); err == nil {
		t.Fatal("want an error for a config.toml that doesn't parse")
	}
	if data, _ := os.ReadFile(path); string(data) != before {
		t.Errorf("unparseable config was overwritten:\n%s", data)
	}
}

// However the config already spells mcp_servers, adding shmem must leave a
// file that parses with both servers in it. A bare [mcp_servers] header
// takes the appended table; an inline table or dotted keys can't be
// extended by a later header, so the file is rewritten.
func TestWireGrokMCP_ExistingMCPServersSpellings(t *testing.T) {
	for name, before := range map[string]string{
		"bare header":  "[mcp_servers]\n[mcp_servers.other]\ncommand = \"other-mcp\"\n",
		"inline table": "mcp_servers = { other = { command = \"other-mcp\" } }\n",
		"dotted keys":  "mcp_servers.other.command = \"other-mcp\"\n",
		"empty header": "[mcp_servers]\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := grokTestHome(t)
			if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := wireGrokMCP("shmem-mcp"); err != nil {
				t.Fatalf("wireGrokMCP: %v", err)
			}
			_, root := readGrokConfig(t, dir)
			servers, _ := root["mcp_servers"].(map[string]any)
			entry, _ := servers["shmem"].(map[string]any)
			if entry["command"] != "shmem-mcp" {
				t.Errorf("shmem entry missing: %v", servers)
			}
			if name != "empty header" && servers["other"] == nil {
				t.Errorf("the existing server was lost: %v", servers)
			}
		})
	}
}

// Another tool's ~/.grok (one community CLI keeps user-settings.json
// there) is not Grok Build; the binary its installer writes, or what a
// first run creates, is.
func TestGrokBuildPresent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	if grokBuildPresent() {
		t.Error("an empty config directory counted as Grok Build")
	}
	if err := os.WriteFile(filepath.Join(home, "user-settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if grokBuildPresent() {
		t.Error("another tool's settings file counted as Grok Build")
	}
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "bin", "grok"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !grokBuildPresent() {
		t.Error("Grok Build's installed binary not recognized")
	}
}

// Grok signs in through shmem's MCP login tool when it has the server: the
// reminder looks in Grok's own config and in Claude Code's, which Grok loads.
func TestAgentHasShmemMCP_Grok(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	t.Setenv("HOME", t.TempDir())
	cwd := t.TempDir()
	if agentHasShmemMCP("grok", cwd) {
		t.Error("no config.toml, but the MCP server was reported wired")
	}
	// Grok loads Claude Code's MCP servers as well as its own.
	claudeWired := t.TempDir()
	if err := os.WriteFile(filepath.Join(claudeWired, ".mcp.json"), []byte(`{"mcpServers":{"shmem":{"command":"shmem-mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !agentHasShmemMCP("grok", claudeWired) {
		t.Error("shmem-mcp in Claude Code's config, which Grok loads, not found")
	}
	if err := wireGrokMCP("/usr/local/bin/shmem-mcp"); err != nil {
		t.Fatal(err)
	}
	if !agentHasShmemMCP("grok", cwd) {
		t.Error("shmem-mcp in Grok's config.toml not found")
	}
}

// A `shmem ask` Grok runs through its shell tool is labeled as a read,
// like one Claude Code runs through Bash.
func TestToolReadMeta_GrokShellRead(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	p := hookToolUseInput{
		ToolName:  "run_terminal_command",
		ToolInput: []byte(`{"command":"cd repo && shmem ask \"why nginx reloads twice\"","description":"ask memory"}`),
	}
	if content := formatToolUseFact(p); !readfact.IsReadCapture(content) {
		t.Fatalf("capture not recognized as a read: %q", content)
	}
	meta := toolReadMeta(p, map[string]string{})
	if meta[readfact.KeyTool] != "shmem ask" || meta[readfact.KeyQuery] != "why nginx reloads twice" {
		t.Errorf("read metadata = %v, want tool shmem ask and its question", meta)
	}
}
