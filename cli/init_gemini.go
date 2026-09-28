package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// runInitGeminiGlobal is the user-level Gemini install: wires
// ~/.gemini/settings.json hooks and writes the memory snippet to
// ~/.gemini/GEMINI.md so every Gemini CLI session — regardless of
// cwd — captures memory and sees the read-loop primer.
func runInitGeminiGlobal() error {
	fmt.Println("shmem init --for gemini-cli --global — install hooks at ~/.gemini/settings.json")
	fmt.Println()

	shmemCmd, _ := resolveBinaryPaths()
	if shmemCmd != "shmem" {
		fmt.Printf("Note: shmem is not on your PATH. Using absolute path:\n")
		fmt.Printf("  shmem: %s\n", shmemCmd)
		fmt.Println()
	}

	if _, err := projects.EnsureDefaultProject(); err != nil {
		return fmt.Errorf("ensure default project: %w", err)
	}
	if _, err := ensureProviderConfigured(bufio.NewReader(os.Stdin)); err != nil {
		return err
	}
	if err := writeGeminiHooks(shmemCmd); err != nil {
		return err
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	geminiMDPath := filepath.Join(homeDir, ".gemini", "GEMINI.md")
	if err := appendAgentDocSnippet(geminiMDPath, claudeMDSnippetCLI, "GEMINI.md"); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Start a new Gemini CLI session to activate.")
	fmt.Println()
	fmt.Println("Every session will auto-save user prompts and Gemini's responses.")
	fmt.Println("Routing is per-directory:")
	fmt.Println("  - recommended: run `shmem init --for gemini-cli` in each repo you work in.")
	fmt.Println("    Projects are shmem's unit of organization and sharing, and they line up")
	fmt.Println("    with how other agent tools already scope work to a directory.")
	fmt.Println("  - sessions anywhere else land in the `default` project")
	fmt.Println()
	fmt.Println("Verify it's working after a conversation:")
	fmt.Printf("  %s admin status\n", shmemCmd)
	fmt.Printf("  %s ask \"what was the last thing we discussed?\"\n", shmemCmd)
	return nil
}

// runInitGeminiProject is the project-scoped Gemini install. Writes
// ./GEMINI.md (the agent's per-project system addendum), the
// .shmem/project marker that routes Gemini sessions in this cwd to a
// dedicated shmem project, and idempotently ensures the user-level
// hooks at ~/.gemini/settings.json are wired (Gemini only reads hooks
// from the user-level file — no project-level hook config exists). For
// users who want shmem to capture every Gemini session even from
// directories without a marker, prefer `shmem init --for gemini-cli --global`.
func runInitGeminiProject(isolate bool) error {
	cwd, _ := os.Getwd()
	projectName := sanitizeProjectName(filepath.Base(cwd))

	fmt.Printf("shmem init --for gemini-cli — Gemini CLI project setup (%s)\n", projectName)
	fmt.Println()

	shmemCmd, _ := resolveBinaryPaths()
	if shmemCmd != "shmem" {
		fmt.Printf("Note: shmem is not on your PATH. Using absolute path:\n")
		fmt.Printf("  shmem: %s\n", shmemCmd)
		fmt.Println()
	}

	// Inherit user's existing default project unless --isolate is set.
	// See initProjectMarker in cli/init.go for the full decision tree.
	if _, err := initProjectMarker(cwd, projectName, isolate); err != nil {
		return err
	}
	if err := writeCallerIdentityToEnv(); err != nil {
		return err
	}
	if _, err := ensureProviderConfigured(bufio.NewReader(os.Stdin)); err != nil {
		return err
	}
	if err := writeGeminiHooks(shmemCmd); err != nil {
		return err
	}
	if err := appendAgentDocSnippet(filepath.Join(cwd, "GEMINI.md"), claudeMDSnippetCLI, "GEMINI.md"); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Start a new Gemini CLI session in this directory to activate.")
	fmt.Println()
	fmt.Printf("Sessions in this directory route to project %q.\n", projectName)
	fmt.Println("Hooks are user-level; sessions in other directories still capture but fall")
	fmt.Println("back to the `default` project (or to other projects with their own .shmem/project marker).")
	fmt.Println()
	fmt.Println("Verify it's working after a conversation:")
	fmt.Printf("  %s admin status\n", shmemCmd)
	fmt.Printf("  %s ask \"what was the last thing we discussed?\"\n", shmemCmd)
	return nil
}

// writeGeminiHooks is the user-level hook-wiring shared by
// runInitGeminiGlobal and runInitGeminiProject. Idempotent.
func writeGeminiHooks(shmemCmd string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	geminiDir := filepath.Join(homeDir, ".gemini")
	if err := os.MkdirAll(geminiDir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", geminiDir, err)
	}

	settingsPath := filepath.Join(geminiDir, "settings.json")
	existing, err := loadExistingSettings(settingsPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a settings.json that can't be parsed; fix or move it and re-run shmem init --for gemini-cli.", settingsPath, err)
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
// SHMEM_CALLER_AGENT in ~/.shmem/.env points elsewhere. Pass "" to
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
