package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	toml "github.com/pelletier/go-toml/v2"
)

// writeCodexHooksAndFeature is the user-level hook-wiring shared by
// runInitCodexGlobal and runInitCodexProject. Idempotent: re-running
// only reshuffles shmem entries to the canonical form and is a no-op
// for the feature flag if already set.
func writeCodexHooksAndFeature(shmemCmd string) error {
	codexDir, err := codexHomeDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", codexDir, err)
	}

	hooksPath := filepath.Join(codexDir, "hooks.json")
	existing, err := loadExistingCodexHooks(hooksPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a hooks.json that can't be parsed; fix or move it and re-run shmem install.", hooksPath, err)
	}
	merged := mergeCodexHooksIntoFile(existing, shmemCmd, "codex-cli")
	hooksData, _ := json.MarshalIndent(merged, "", "  ")
	if err := os.WriteFile(hooksPath, append(hooksData, '\n'), 0600); err != nil {
		return fmt.Errorf("write %s: %w", hooksPath, err)
	}
	fmt.Printf("  wrote %s\n", hooksPath)

	configPath := filepath.Join(codexDir, "config.toml")
	if err := ensureCodexHooksFeatureEnabled(configPath); err != nil {
		return fmt.Errorf("enable hooks feature: %w", err)
	}
	fmt.Printf("  set features.hooks=true in %s\n", configPath)
	return nil
}

// loadExistingCodexHooks reads ~/.codex/hooks.json. The on-disk shape is
// {"hooks": {"<EventName>": [...]}} — the same shape Claude Code uses
// for the `hooks` key inside settings.json. We return the wrapper map
// so callers can pass it through mergeHooksIntoSettings unchanged.
func loadExistingCodexHooks(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return parsed, nil
}

// mergeCodexHooksIntoFile reuses mergeHooksIntoSettings — Codex's
// hooks.json wire shape is identical to Claude Code's settings.json, and
// Codex emits UserPromptSubmit/PostToolUse/Stop with the same field
// names, so shmem's existing hook subcommands handle Codex payloads
// unchanged. callerAgent is baked into the hook command (typically
// "codex-cli") so facts get the right caller_agent label.
func mergeCodexHooksIntoFile(existing map[string]any, shmemCmd, callerAgent string) map[string]any {
	return mergeHooksIntoSettings(existing, shmemCmd, callerAgent)
}

// ensureCodexHooksFeatureEnabled sets [features] hooks = true in
// ~/.codex/config.toml. Codex requires this flag to actually execute
// hooks — without it, hooks.json is parsed but ignored. The flag was
// named codex_hooks before Codex deprecated that spelling (every
// session start printed a red deprecation warning telling the user to
// switch); we write the current name and migrate away a codex_hooks
// key a previous shmem init (or the user) set, exactly as the
// deprecation message instructs.
//
// We round-trip through go-toml/v2 to preserve all unrelated keys but
// not user comments (go-toml/v2 doesn't preserve comments on rewrite).
// Comment loss is the price for a simple, safe value-set; an
// alternative line-based editor would be more invasive in failure
// modes. Idempotent: a no-op when the flag is already true and no
// deprecated key remains.
func ensureCodexHooksFeatureEnabled(path string) error {
	var root map[string]any
	if data, err := os.ReadFile(path); err == nil {
		if err := toml.Unmarshal(data, &root); err != nil {
			return fmt.Errorf("parse %s: %w\n\nRefusing to overwrite a config.toml that can't be parsed; fix or move it and re-run shmem install.", path, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if root == nil {
		root = make(map[string]any)
	}

	features, _ := root["features"].(map[string]any)
	if features == nil {
		features = make(map[string]any)
	}
	_, hadDeprecated := features["codex_hooks"]
	if v, ok := features["hooks"].(bool); ok && v && !hadDeprecated {
		return nil
	}
	features["hooks"] = true
	delete(features, "codex_hooks")
	root["features"] = features

	out, err := toml.Marshal(root)
	if err != nil {
		return fmt.Errorf("marshal config.toml: %w", err)
	}
	return os.WriteFile(path, out, 0600)
}
