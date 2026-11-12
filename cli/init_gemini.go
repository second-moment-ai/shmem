package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// writeGeminiHooks is the user-level hook-wiring shared by
// runInitGeminiGlobal and runInitGeminiProject. Idempotent.
func writeGeminiHooks(shmemCmd string) error {
	geminiDir := geminiConfigDir()
	if err := os.MkdirAll(geminiDir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", geminiDir, err)
	}

	settingsPath := filepath.Join(geminiDir, "settings.json")
	existing, err := loadExistingSettings(settingsPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a settings.json that can't be parsed; fix or move it and re-run shmem install.", settingsPath, err)
	}
	merged := mergeGeminiHooksIntoSettings(existing, shmemCmd, "gemini-cli")
	settingsData, _ := json.MarshalIndent(merged, "", "  ")
	if err := os.WriteFile(settingsPath, append(settingsData, '\n'), 0600); err != nil {
		return fmt.Errorf("write %s: %w", settingsPath, err)
	}
	fmt.Printf("  wrote %s\n", settingsPath)
	return nil
}

// mergeGeminiHooksIntoSettings adds shmem's BeforeAgent and AfterAgent
// hook entries to ~/.gemini/settings.json, preserving every other key,
// every other hook event, and any non-shmem matcher groups under the
// events shmem owns. Re-running strips shmem's previous entries before
// adding the current ones — same contract as mergeHooksIntoSettings.
//
// Gemini's settings.json uses the same nested matcher-group shape as
// Claude Code's settings.json, so we reuse stripShmemHookEntries.
//
// callerAgent is baked into the hook command (typically "gemini-cli")
// so facts captured here get the right caller_agent label even when
// SHMEM_CALLER_AGENT points elsewhere. Pass "" to
// write hook commands without the flag.
func mergeGeminiHooksIntoSettings(existing map[string]any, shmemCmd, callerAgent string) map[string]any {
	if existing == nil {
		existing = make(map[string]any)
	}

	hooks, _ := existing["hooks"].(map[string]any)
	if hooks == nil {
		hooks = make(map[string]any)
	}

	agentSuffix := ""
	if callerAgent != "" {
		agentSuffix = " --caller-agent " + callerAgent
	}

	// Gemini's `timeout` field is in MILLISECONDS (Claude Code and Codex use
	// seconds — easy to miss). 10000 = 10s, matching Claude's 10s budget.
	shmemEntries := map[string]map[string]any{
		"BeforeAgent": {
			"type":    "command",
			"command": shmemCmd + " hook user-message" + agentSuffix,
			"timeout": 10000,
		},
		"AfterAgent": {
			"type":    "command",
			"command": shmemCmd + " hook gemini-response" + agentSuffix,
			"timeout": 10000,
		},
	}

	for event, entry := range shmemEntries {
		groups, _ := hooks[event].([]any)
		groups = stripShmemHookEntries(groups, shmemCmd)
		groups = append(groups, map[string]any{
			"hooks": []any{entry},
		})
		hooks[event] = groups
	}

	existing["hooks"] = hooks
	return existing
}
