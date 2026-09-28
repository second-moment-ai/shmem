package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestWriteOpenCodeMCPConfig_CorrectKeyNames verifies that the output JSON uses
// the keys OpenCode actually accepts: "plugin" (singular, not "plugins"),
// "environment" (not "env"), and command as an array.
func TestWriteOpenCodeMCPConfig_CorrectKeyNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ := os.ReadFile(path)
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse: %v", err)
	}

	if _, ok := cfg["plugin"]; !ok {
		t.Error(`"plugin" key missing`)
	}
	if _, ok := cfg["plugins"]; ok {
		t.Error(`stale "plugins" (plural) key must not be written`)
	}

	mcp, _ := cfg["mcp"].(map[string]any)
	shmem, _ := mcp["shmem"].(map[string]any)

	if _, ok := shmem["environment"]; !ok {
		t.Error(`mcp.shmem."environment" key missing`)
	}
	if _, ok := shmem["env"]; ok {
		t.Error(`stale mcp.shmem."env" key must not be written`)
	}

	switch shmem["command"].(type) {
	case []any:
		// correct — JSON arrays unmarshal as []any
	case string:
		t.Error(`mcp.shmem."command" must be an array, got string`)
	default:
		t.Errorf(`mcp.shmem."command" unexpected type %T`, shmem["command"])
	}
}

// TestWriteOpenCodeMCPConfig_StripsStaleLegacyKeys verifies that re-running
// init on a config written by shmem ≤v0.2.23 removes the stale "plugins" and
// mcp.shmem."env" keys that cause OpenCode to reject the config.
func TestWriteOpenCodeMCPConfig_StripsStaleLegacyKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")

	old := map[string]any{
		"plugins": []any{"shmem-opencode"},
		"mcp": map[string]any{
			"shmem": map[string]any{
				"command": "shmem-mcp",
				"enabled": true,
				"env":     map[string]any{"SHMEM_CALLER_AGENT": "opencode"},
				"type":    "local",
			},
		},
	}
	data, _ := json.MarshalIndent(old, "", "  ")
	os.WriteFile(path, data, 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ = os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	if _, ok := cfg["plugins"]; ok {
		t.Error(`stale "plugins" key not removed after migration`)
	}
	if _, ok := cfg["plugin"]; !ok {
		t.Error(`"plugin" key missing after migration`)
	}

	mcp, _ := cfg["mcp"].(map[string]any)
	shmem, _ := mcp["shmem"].(map[string]any)
	if _, ok := shmem["env"]; ok {
		t.Error(`stale mcp.shmem."env" key not removed after migration`)
	}
	if _, ok := shmem["environment"]; !ok {
		t.Error(`mcp.shmem."environment" missing after migration`)
	}
}

// TestWriteOpenCodeMCPConfig_Idempotent verifies that running init three times
// does not accumulate duplicate "shmem-opencode" entries in the plugin array.
func TestWriteOpenCodeMCPConfig_Idempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	for i := 0; i < 3; i++ {
		if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}

	data, _ := os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	plugins := openCodePluginsList(cfg)
	var count int
	for _, p := range plugins {
		if p == "shmem-opencode" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected 1 shmem-opencode entry after 3 inits, got %d: %v", count, plugins)
	}
}

// TestWriteOpenCodeMCPConfig_PreservesUnrelatedKeys verifies that other
// top-level config keys (e.g. "$schema", "keybindings") survive a merge.
func TestWriteOpenCodeMCPConfig_PreservesUnrelatedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")

	existing := map[string]any{
		"$schema":     "https://opencode.ai/config.json",
		"keybindings": map[string]any{"submit": "ctrl+enter"},
		"mcp":         map[string]any{},
	}
	data, _ := json.MarshalIndent(existing, "", "  ")
	os.WriteFile(path, data, 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ = os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	if cfg["$schema"] != "https://opencode.ai/config.json" {
		t.Errorf(`"$schema" lost: %v`, cfg["$schema"])
	}
	kb, _ := cfg["keybindings"].(map[string]any)
	if kb["submit"] != "ctrl+enter" {
		t.Errorf(`"keybindings.submit" lost: %v`, cfg["keybindings"])
	}
}

// TestWriteOpenCodeMCPConfig_PreservesExistingPlugins verifies that other
// plugins in the "plugin" array survive a merge.
func TestWriteOpenCodeMCPConfig_PreservesExistingPlugins(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")

	existing := map[string]any{
		"plugin": []any{"some-other-plugin"},
		"mcp":    map[string]any{},
	}
	data, _ := json.MarshalIndent(existing, "", "  ")
	os.WriteFile(path, data, 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ = os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	found := map[string]bool{}
	for _, p := range openCodePluginsList(cfg) {
		found[p] = true
	}
	if !found["some-other-plugin"] {
		t.Error("pre-existing plugin entry lost")
	}
	if !found["shmem-opencode"] {
		t.Error("shmem-opencode not added")
	}
}

// TestWriteOpenCodeMCPConfig_RefusesToOverwriteMalformed verifies that a
// config file that cannot be parsed is rejected rather than silently overwritten.
func TestWriteOpenCodeMCPConfig_RefusesToOverwriteMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	os.WriteFile(path, []byte("{not valid json"), 0600)

	err := writeOpenCodeMCPConfig(path, "shmem-mcp", false)
	if err == nil {
		t.Fatal("expected error on malformed config, got nil")
	}
}
