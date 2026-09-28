package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// runInitCodexGlobal is the user-level Codex install: wires
// ~/.codex/hooks.json, enables the hooks feature flag in
// ~/.codex/config.toml, and writes the memory snippet to
// ~/.codex/AGENTS.md so every Codex session — regardless of cwd —
// captures memory and sees the read-loop primer.
//
// Codex's hooks.json schema matches Claude Code's settings.json `hooks`
// key exactly (verified against codex-rs/config/src/hooks_tests.rs in
// openai/codex), and Codex's UserPromptSubmit/PostToolUse/Stop wire
// payloads use the same field names as Claude (`prompt`, `tool_name`,
// `tool_input`, `tool_response`, `last_assistant_message`, `cwd`), so
// shmem's existing hook subcommands work unchanged.
func runInitCodexGlobal() error {
	fmt.Println("shmem init --for codex-cli --global — install hooks at ~/.codex/hooks.json")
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
	if err := writeCodexHooksAndFeature(shmemCmd); err != nil {
		return err
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	agentsMDPath := filepath.Join(homeDir, ".codex", "AGENTS.md")
	if err := appendAgentDocSnippet(agentsMDPath, claudeMDSnippetCLI, "AGENTS.md"); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Start a new Codex CLI session to activate.")
	fmt.Println()
	fmt.Println("Every session will auto-save user prompts, tool uses, and Codex's responses.")
	fmt.Println("Routing is per-directory:")
	fmt.Println("  - recommended: run `shmem init --for codex-cli` in each repo you work in.")
	fmt.Println("    Projects are shmem's unit of organization and sharing, and they line up")
	fmt.Println("    with how other agent tools already scope work to a directory.")
	fmt.Println("  - sessions anywhere else land in the `default` project")
	fmt.Println()
	fmt.Println("Verify it's working after a conversation:")
	fmt.Printf("  %s admin status\n", shmemCmd)
	fmt.Printf("  %s ask \"what was the last thing we discussed?\"\n", shmemCmd)
	return nil
}

// runInitCodexProject is the project-scoped Codex install. Writes
// ./AGENTS.md (the agent's per-project system addendum), the
// .shmem/project marker that routes Codex sessions in this cwd to a
// dedicated shmem project, and idempotently ensures the user-level
// hooks at ~/.codex/hooks.json are wired (Codex only reads hooks from
// the user-level file — no project-level hook config exists). For
// users who want shmem to capture every Codex session even from
// directories without a marker, prefer `shmem init --for codex-cli --global`.
func runInitCodexProject(isolate bool) error {
	cwd, _ := os.Getwd()
	projectName := sanitizeProjectName(filepath.Base(cwd))

	fmt.Printf("shmem init --for codex-cli — Codex CLI project setup (%s)\n", projectName)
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

	// Hooks live user-level (Codex's only supported location). Wire them
	// idempotently — re-running across multiple project inits is fine.
	if err := writeCodexHooksAndFeature(shmemCmd); err != nil {
		return err
	}

	// Project AGENTS.md gets the same memory snippet that --global writes
	// to ~/.codex/AGENTS.md. Codex merges both at session start, so the
	// content is the same either way; placing it in the project lets
	// users see it next to their other project docs and version-control
	// any edits.
	if err := appendAgentDocSnippet(filepath.Join(cwd, "AGENTS.md"), claudeMDSnippetCLI, "AGENTS.md"); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Start a new Codex CLI session in this directory to activate.")
	fmt.Println()
	fmt.Printf("Sessions in this directory route to project %q.\n", projectName)
	fmt.Println("Hooks are user-level; sessions in other directories still capture but fall")
	fmt.Println("back to the `default` project (or to other projects with their own .shmem/project marker).")

	probes := probeImportSources()
	printImportOffer(os.Stdout, probes)
	maybeRunImports(os.Stdin, os.Stdout, probes)

	fmt.Println()
	fmt.Println("Verify it's working after a conversation:")
	fmt.Printf("  %s admin status\n", shmemCmd)
	fmt.Printf("  %s ask \"what was the last thing we discussed?\"\n", shmemCmd)
	return nil
}

// writeCodexHooksAndFeature is the user-level hook-wiring shared by
// runInitCodexGlobal and runInitCodexProject. Idempotent: re-running
// only reshuffles shmem entries to the canonical form and is a no-op
// for the feature flag if already set.
func writeCodexHooksAndFeature(shmemCmd string) error {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}
	codexDir := filepath.Join(homeDir, ".codex")
	if err := os.MkdirAll(codexDir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", codexDir, err)
	}

	hooksPath := filepath.Join(codexDir, "hooks.json")
	existing, err := loadExistingCodexHooks(hooksPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a hooks.json that can't be parsed; fix or move it and re-run shmem init --for codex-cli.", hooksPath, err)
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
			return fmt.Errorf("parse %s: %w\n\nRefusing to overwrite a config.toml that can't be parsed; fix or move it and re-run shmem init --for codex-cli.", path, err)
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
