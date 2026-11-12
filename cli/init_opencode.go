package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// runInitOpenCodeGlobal wires the shmem MCP server into the OpenCode global
// config at ~/.config/opencode/opencode.json and adds "shmem-opencode" to the
// plugins array. The MCP server is the primary capture path; shmem-opencode
// (chat.message + experimental.text.complete hooks) provides secondary capture.
func runInitOpenCodeGlobal() error {
	fmt.Println("shmem init --for opencode --global — install MCP config at ~/.config/opencode/opencode.json")
	fmt.Println()

	_, shmemMCP := resolveBinaryPaths()

	if _, err := projects.EnsureDefaultProject(); err != nil {
		return fmt.Errorf("ensure default project: %w", err)
	}
	if _, err := ensureProviderConfigured(bufio.NewReader(os.Stdin)); err != nil {
		return err
	}

	configPath := filepath.Join(openCodeConfigDir(), "opencode.json")
	if err := writeOpenCodeMCPConfig(configPath, shmemMCP, true); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Restart OpenCode to activate.")
	fmt.Println()
	fmt.Println("The shmem MCP server is now registered in OpenCode's global config.")
	fmt.Println("Use ask_memory / recall_memory / add_memory from within OpenCode sessions.")
	fmt.Println()
	fmt.Println("To import your existing OpenCode history:")
	fmt.Println("  shmem import --from opencode")
	return nil
}

// runInitOpenCodeProject wires the shmem MCP server into ./opencode.json
// (project-scoped OpenCode config) and writes a .shmem/project marker so
// facts captured via MCP route to this project rather than default.
func runInitOpenCodeProject(isolate bool) error {
	cwd, _ := os.Getwd()
	projectName := sanitizeProjectName(filepath.Base(cwd))

	fmt.Printf("shmem init --for opencode — OpenCode project setup (%s)\n", projectName)
	fmt.Println()

	_, shmemMCP := resolveBinaryPaths()

	if _, err := initProjectMarker(cwd, projectName, isolate); err != nil {
		return err
	}
	if err := writeCallerIdentityToEnv(); err != nil {
		return err
	}
	if _, err := ensureProviderConfigured(bufio.NewReader(os.Stdin)); err != nil {
		return err
	}

	configPath := filepath.Join(cwd, "opencode.json")
	if err := writeOpenCodeMCPConfig(configPath, shmemMCP, false); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Restart OpenCode in this directory to activate.")
	fmt.Println()
	fmt.Printf("Sessions in this directory route to project %q.\n", projectName)
	fmt.Println()
	fmt.Println("To import your existing OpenCode history:")
	fmt.Println("  shmem import --from opencode")

	probes := probeImportSources()
	printImportOffer(os.Stdout, probes)
	maybeRunImports(os.Stdin, os.Stdout, probes)
	return nil
}

// writeOpenCodeMCPConfig reads any existing opencode.json at path, merges in
// the shmem MCP server entry and the "shmem-opencode" plugin, then writes it
// back. Idempotent: re-running overwrites only the shmem-specific keys.
func writeOpenCodeMCPConfig(path, shmemMCP string, isGlobal bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	var config map[string]any
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &config); err != nil {
			return fmt.Errorf("parse %s: %w\n\nRefusing to overwrite a config that can't be parsed; fix or move it and re-run shmem init --for opencode.", path, err)
		}
	}
	if config == nil {
		config = make(map[string]any)
	}

	// Merge the shmem MCP server entry under config["mcp"]["shmem"].
	mcp, _ := config["mcp"].(map[string]any)
	if mcp == nil {
		mcp = make(map[string]any)
	}

	// The env file's value isn't in the environment on the run that
	// first writes it, so fall back to the same identity it records.
	callerUser := os.Getenv("SHMEM_CALLER_USER")
	if callerUser == "" {
		callerUser = currentUser() + "@" + shortHostname()
	}
	env := map[string]any{
		"SHMEM_CALLER_AGENT": "opencode",
	}
	if callerUser != "" {
		env["SHMEM_CALLER_USER"] = callerUser
	}

	mcp["shmem"] = map[string]any{
		"type":        "local",
		"command":     []string{shmemMCP},
		"enabled":     true,
		"environment": env,
	}
	config["mcp"] = mcp

	// Remove stale keys from older shmem versions.
	delete(config, "plugins")
	if mcp != nil {
		if shmemEntry, ok := mcp["shmem"].(map[string]any); ok {
			delete(shmemEntry, "env")
		}
	}

	// Add "shmem-opencode" to the plugin array if not already present.
	plugins := openCodePluginsList(config)
	found := false
	for _, p := range plugins {
		if p == "shmem-opencode" {
			found = true
			break
		}
	}
	if !found {
		plugins = append(plugins, "shmem-opencode")
	}
	config["plugin"] = plugins

	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Printf("  wrote %s\n", path)
	return nil
}

// openCodePluginsList extracts the plugin array from an opencode config map.
// Returns an empty slice if the key is absent or has an incompatible type.
func openCodePluginsList(config map[string]any) []string {
	raw, ok := config["plugin"]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
