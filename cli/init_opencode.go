package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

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
			return fmt.Errorf("parse %s: %w\n\nRefusing to overwrite a config that can't be parsed; fix or move it and re-run shmem install.", path, err)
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
	env := withRootEnv(map[string]any{
		"SHMEM_CALLER_AGENT": "opencode",
	})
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

	setOpenCodePlugin(config, openCodePluginSpec(trimVersion(binaryVersion)))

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

// openCodePluginName is the npm package of shmem's OpenCode capture plugin.
const openCodePluginName = "shmem-opencode"

var releaseVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// openCodePluginSpec returns the plugin entry for shmem version v. A release
// pins its own plugin version, so OpenCode installs that version instead of
// reusing whatever it cached for an unversioned entry: it never re-fetches
// those on its own. Dev builds, and releases whose plugin isn't on npm, get
// the bare name.
func openCodePluginSpec(v string) string {
	if !releaseVersionRE.MatchString(v) || !openCodePluginPublished(v) {
		return openCodePluginName
	}
	return openCodePluginName + "@" + v
}

// openCodePluginPublished reports whether npm has version v of the plugin.
// A var so tests can stub out the network.
var openCodePluginPublished = func(v string) bool {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Head("https://registry.npmjs.org/" + openCodePluginName + "/" + v)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// isShmemOpenCodePlugin reports whether a plugin entry is shmem's, bare or
// with any version or tag.
func isShmemOpenCodePlugin(entry any) bool {
	s, ok := entry.(string)
	return ok && (s == openCodePluginName || strings.HasPrefix(s, openCodePluginName+"@"))
}

// setOpenCodePlugin makes spec the config's only shmem plugin entry, in the
// place of the first existing one, and keeps every other entry as it is.
func setOpenCodePlugin(config map[string]any, spec string) {
	var plugins []any
	switch v := config["plugin"].(type) {
	case []any:
		plugins = v
	case []string:
		for _, s := range v {
			plugins = append(plugins, s)
		}
	}
	out := make([]any, 0, len(plugins)+1)
	placed := false
	for _, p := range plugins {
		if !isShmemOpenCodePlugin(p) {
			out = append(out, p)
		} else if !placed {
			out = append(out, spec)
			placed = true
		}
	}
	if !placed {
		out = append(out, spec)
	}
	config["plugin"] = out
}

// refreshOpenCodePlugin repins the shmem plugin entry in OpenCode's global
// config to version v, after an upgrade. It leaves a config without a shmem
// entry alone, and reports whether it changed the file.
func refreshOpenCodePlugin(v string) (string, bool, error) {
	dir := openCodeConfigDir()
	if dir == "" {
		return "", false, nil
	}
	path := filepath.Join(dir, "opencode.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return path, false, nil
		}
		return path, false, err
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return path, false, fmt.Errorf("parse %s: %w", path, err)
	}
	list, _ := config["plugin"].([]any)
	spec := openCodePluginSpec(v)
	n, current := 0, false
	for _, p := range list {
		if isShmemOpenCodePlugin(p) {
			n++
			current = current || p == spec
		}
	}
	if n == 0 || (n == 1 && current) {
		return path, false, nil
	}
	setOpenCodePlugin(config, spec)
	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return path, false, fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0600); err != nil {
		return path, false, fmt.Errorf("write %s: %w", path, err)
	}
	return path, true, nil
}
