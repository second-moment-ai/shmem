package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
)

// Codex hooks.json uses the same wire shape as Claude Code's
// settings.json. mergeCodexHooksIntoFile is a thin wrapper around
// mergeHooksIntoSettings, so the regression coverage in
// init_test.go already exercises the hook-merge logic. These tests
// focus on the Codex-specific bits: file shape on disk, dedup across
// re-runs, and the config.toml feature-flag setter.

func TestMergeCodexHooks_WiresThreeShmemEvents(t *testing.T) {
	merged := mergeCodexHooksIntoFile(nil, "shmem", "codex-cli")
	hooks, _ := merged["hooks"].(map[string]any)
	if hooks == nil {
		t.Fatalf("merged result has no hooks key: %+v", merged)
	}

	want := map[string]string{
		"UserPromptSubmit": "shmem hook user-message",
		"PostToolUse":      "shmem hook tool-use",
		"Stop":             "shmem hook response",
	}
	for event, prefix := range want {
		groups, _ := hooks[event].([]any)
		if len(groups) != 1 {
			t.Fatalf("event %s: expected 1 matcher group, got %d", event, len(groups))
		}
		cmds := commandsIn(groups[0])
		if len(cmds) != 1 || !strings.HasPrefix(cmds[0], prefix) {
			t.Errorf("event %s: command %q does not start with %q", event, cmds, prefix)
		}
	}
}

// Re-running --codex must not accumulate shmem entries in hooks.json.
func TestMergeCodexHooks_ReinitDeduplicatesShmemEntries(t *testing.T) {
	settings := map[string]any{}
	settings = mergeCodexHooksIntoFile(settings, "shmem", "codex-cli")
	settings = mergeCodexHooksIntoFile(settings, "shmem", "codex-cli")
	settings = mergeCodexHooksIntoFile(settings, "shmem", "codex-cli")

	hooks := settings["hooks"].(map[string]any)
	for _, event := range []string{"UserPromptSubmit", "PostToolUse", "Stop"} {
		groups := hooks[event].([]any)
		var shmemCount int
		for _, g := range groups {
			for _, c := range commandsIn(g) {
				if strings.HasPrefix(c, "shmem hook ") {
					shmemCount++
				}
			}
		}
		if shmemCount != 1 {
			t.Errorf("event %s has %d shmem entries after 3 inits, want 1", event, shmemCount)
		}
	}
}

// Other top-level keys in hooks.json (if any — Codex's published shape
// only has `hooks`, but a future field shouldn't get clobbered) survive
// a merge.
func TestMergeCodexHooks_PreservesUnrelatedTopLevelKeys(t *testing.T) {
	existing := map[string]any{
		"version": "1",
		"hooks":   map[string]any{},
	}
	got := mergeCodexHooksIntoFile(existing, "shmem", "codex-cli")
	if got["version"] != "1" {
		t.Errorf("version key was clobbered: %+v", got)
	}
}

// The merger output must serialize to JSON parseable by Codex, with
// the documented {"hooks": {<EventName>: [<group>, ...]}} top-level
// shape.
func TestMergeCodexHooks_ProducesValidJSON(t *testing.T) {
	merged := mergeCodexHooksIntoFile(nil, "shmem", "codex-cli")
	data, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	hooks, ok := parsed["hooks"].(map[string]any)
	if !ok {
		t.Fatalf(`top-level "hooks" key missing or wrong type: %+v`, parsed)
	}
	for _, event := range []string{"UserPromptSubmit", "PostToolUse", "Stop"} {
		if _, ok := hooks[event].([]any); !ok {
			t.Errorf("hooks.%s missing or not an array: %+v", event, hooks)
		}
	}
}

// ensureCodexHooksFeatureEnabled sets features.hooks=true on a
// fresh install (no config.toml present).
func TestEnsureCodexHooksFeatureEnabled_FreshInstall(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")

	if err := ensureCodexHooksFeatureEnabled(path); err != nil {
		t.Fatalf("ensure failed: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	features, _ := parsed["features"].(map[string]any)
	if v, _ := features["hooks"].(bool); !v {
		t.Errorf("features.hooks not set: %+v", parsed)
	}
}

// Pre-existing config.toml keys must survive: we only add the feature
// flag, never rewrite or drop other settings.
func TestEnsureCodexHooksFeatureEnabled_PreservesExistingKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	original := []byte(`model = "gpt-5"

[mcp_servers.foo]
command = "/usr/local/bin/foo"
args = ["--flag"]

[features]
some_other_flag = true
`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := ensureCodexHooksFeatureEnabled(path); err != nil {
		t.Fatalf("ensure failed: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}

	if parsed["model"] != "gpt-5" {
		t.Errorf("model key lost: %+v", parsed)
	}
	mcp, _ := parsed["mcp_servers"].(map[string]any)
	foo, _ := mcp["foo"].(map[string]any)
	if foo["command"] != "/usr/local/bin/foo" {
		t.Errorf("mcp_servers.foo.command lost: %+v", parsed)
	}
	features, _ := parsed["features"].(map[string]any)
	if v, _ := features["some_other_flag"].(bool); !v {
		t.Errorf("features.some_other_flag lost: %+v", parsed)
	}
	if v, _ := features["hooks"].(bool); !v {
		t.Errorf("features.hooks not set: %+v", parsed)
	}
}

// A config carrying the deprecated codex_hooks flag (written by an
// older shmem init) is migrated: hooks=true set, codex_hooks removed —
// exactly what Codex's deprecation warning instructs, so the warning
// stops appearing.
func TestEnsureCodexHooksFeatureEnabled_MigratesDeprecatedFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[features]\ncodex_hooks = true\n"), 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if err := ensureCodexHooksFeatureEnabled(path); err != nil {
		t.Fatalf("ensure failed: %v", err)
	}

	data, _ := os.ReadFile(path)
	var parsed map[string]any
	if err := toml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	features, _ := parsed["features"].(map[string]any)
	if v, _ := features["hooks"].(bool); !v {
		t.Errorf("features.hooks not set after migration: %+v", parsed)
	}
	if _, still := features["codex_hooks"]; still {
		t.Errorf("deprecated features.codex_hooks still present: %+v", parsed)
	}
}

// Calling ensure twice is a no-op the second time.
func TestEnsureCodexHooksFeatureEnabled_Idempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := ensureCodexHooksFeatureEnabled(path); err != nil {
		t.Fatalf("first call: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read1: %v", err)
	}
	if err := ensureCodexHooksFeatureEnabled(path); err != nil {
		t.Fatalf("second call: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read2: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("file changed on second call:\nbefore %q\nafter  %q", first, second)
	}
}

// A malformed config.toml must be rejected, not silently overwritten.
func TestEnsureCodexHooksFeatureEnabled_RefusesToOverwriteMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("this is = not [valid toml"), 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	err := ensureCodexHooksFeatureEnabled(path)
	if err == nil {
		t.Fatalf("expected error on malformed config.toml")
	}
	if !strings.Contains(err.Error(), "Refusing to overwrite") {
		t.Errorf("error should explain the refusal, got: %v", err)
	}
}

// loadExistingCodexHooks returns nil for missing files (fresh install)
// and rejects malformed JSON.
func TestLoadExistingCodexHooks(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.json")
	got, err := loadExistingCodexHooks(missing)
	if err != nil {
		t.Errorf("missing file should be nil/nil, got err=%v", err)
	}
	if got != nil {
		t.Errorf("missing file should return nil map, got %+v", got)
	}

	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := loadExistingCodexHooks(bad); err == nil {
		t.Errorf("malformed JSON should error")
	}
}

// Codex's hook review names each hook by its statusMessage; without one
// it shows "Unnamed hook".
func TestMergeCodexHooks_EveryHookIsNamed(t *testing.T) {
	merged := mergeCodexHooksIntoFile(nil, "/usr/local/bin/shmem", "codex-cli")
	hooks := merged["hooks"].(map[string]any)
	for event, groups := range hooks {
		for _, g := range groups.([]any) {
			for _, h := range g.(map[string]any)["hooks"].([]any) {
				if msg, _ := h.(map[string]any)["statusMessage"].(string); msg == "" {
					t.Errorf("%s hook has no statusMessage: %v", event, h)
				}
			}
		}
	}
}
