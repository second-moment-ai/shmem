package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// writeOpenCodeMCPConfig reads any existing opencode.json at path, merges in
// the shmem MCP server entry, the "shmem-opencode" plugin and the memory
// primer, then writes it back. Idempotent: re-running overwrites only the
// shmem-specific keys.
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
	env := map[string]any{
		"SHMEM_CALLER_AGENT": "opencode",
	}
	if callerUser != "" {
		env["SHMEM_CALLER_USER"] = callerUser
	}

	mcp["shmem"] = map[string]any{
		"type":        "local",
		"command":     append([]string{shmemMCP}, mcpRootArgs()...),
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

	setOpenCodePlugin(config, openCodePluginSpec(config, trimVersion(binaryVersion)))

	primer, err := writeOpenCodePrimer(dir)
	if err != nil {
		return err
	}
	addOpenCodeInstruction(config, primer)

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

// openCodePrimerFile is the memory primer shmem owns in OpenCode's config
// directory, the counterpart of the section install adds to CLAUDE.md,
// AGENTS.md and GEMINI.md for the other agents.
const openCodePrimerFile = "shmem.md"

// writeOpenCodePrimer writes the memory primer into dir and returns its
// path. The file is shmem's alone, so it is rewritten whole on every run.
//
// It is listed under "instructions" rather than added to a global
// AGENTS.md because instructions files are additive. OpenCode 1.x reads
// ~/.claude/CLAUDE.md only while no global AGENTS.md exists, so creating
// one would hide a Claude Code user's own instructions from OpenCode.
func writeOpenCodePrimer(dir string) (string, error) {
	path := filepath.Join(dir, openCodePrimerFile)
	if err := os.WriteFile(path, []byte(claudeMDSnippet), 0644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Printf("  wrote %s\n", path)
	return path, nil
}

// addOpenCodeInstruction appends path to config's "instructions" list
// unless it is already there, keeping every other entry.
func addOpenCodeInstruction(config map[string]any, path string) {
	var out []any
	switch v := config["instructions"].(type) {
	case []any:
		out = v
	case string:
		out = []any{v}
	}
	for _, p := range out {
		if p == path {
			config["instructions"] = out
			return
		}
	}
	config["instructions"] = append(out, path)
}

// openCodePluginName is the npm package of shmem's OpenCode capture plugin.
const openCodePluginName = "shmem-opencode"

var releaseVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// In a config shmem can't parse: a local plugin entry
// (isLocalShmemOpenCodePlugin), and an npm one.
var (
	localOpenCodePluginRE = regexp.MustCompile(`"file://[^"]*/` + openCodePluginName + `(/index\.ts)?/?"`)
	npmOpenCodePluginRE   = regexp.MustCompile(`"` + openCodePluginName + `(@[^"]*)?"`)
)

// openCodePluginSpec returns the plugin entry for shmem version v in
// config. A release pins its own plugin version, so OpenCode installs that
// version instead of reusing whatever it cached for an unversioned entry:
// it never re-fetches those on its own. When npm can't confirm the version
// (a dev build, an unpublished release, or no network), a pinned entry
// already in config is kept, and otherwise the entry is the bare name.
func openCodePluginSpec(config map[string]any, v string) string {
	if releaseVersionRE.MatchString(v) && openCodePluginPublished(v) {
		return openCodePluginName + "@" + v
	}
	for _, p := range openCodePlugins(config) {
		if s, ok := p.(string); ok && isShmemOpenCodePlugin(s) &&
			releaseVersionRE.MatchString(strings.TrimPrefix(s, openCodePluginName+"@")) {
			return s
		}
	}
	return openCodePluginName
}

// openCodePlugins returns config's plugin list.
func openCodePlugins(config map[string]any) []any {
	switch v := config["plugin"].(type) {
	case []any:
		return v
	case []string:
		out := make([]any, len(v))
		for i, s := range v {
			out[i] = s
		}
		return out
	}
	return nil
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

// isLocalShmemOpenCodePlugin reports whether a plugin entry loads shmem's
// plugin from disk, as a developer points OpenCode at a checkout:
// file://.../shmem-opencode, or that directory's index.ts.
func isLocalShmemOpenCodePlugin(entry any) bool {
	s, ok := entry.(string)
	if !ok || !strings.HasPrefix(s, "file://") {
		return false
	}
	p := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(s, "file://"), "/"), "/index.ts")
	return p[strings.LastIndex(p, "/")+1:] == openCodePluginName
}

// hasLocalShmemOpenCodePlugin reports whether config loads shmem's plugin
// from disk.
func hasLocalShmemOpenCodePlugin(config map[string]any) bool {
	return slices.ContainsFunc(openCodePlugins(config), isLocalShmemOpenCodePlugin)
}

// setOpenCodePlugin makes spec the config's only shmem plugin entry, in the
// place of the first existing one, and keeps every other entry as it is.
// A local entry (isLocalShmemOpenCodePlugin) is shmem's plugin already: it
// is kept instead of spec, and npm entries beside it, which would load the
// plugin twice, are dropped.
func setOpenCodePlugin(config map[string]any, spec string) {
	plugins := openCodePlugins(config)
	out := make([]any, 0, len(plugins)+1)
	placed := hasLocalShmemOpenCodePlugin(config)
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
// entry alone, and reports whether it changed the file. A config it can't
// parse as plain JSON (opencode.jsonc, or comments) is not rewritten: the
// error says which entry to set by hand.
func refreshOpenCodePlugin(v string) (string, bool, error) {
	dir := openCodeConfigDir()
	if dir == "" {
		return "", false, nil
	}
	for _, name := range []string{"opencode.json", "opencode.jsonc"} {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return path, false, err
		}
		return refreshOpenCodePluginFile(path, data, v)
	}
	return "", false, nil
}

func refreshOpenCodePluginFile(path string, data []byte, v string) (string, bool, error) {
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		if !strings.Contains(string(data), openCodePluginName) {
			return path, false, nil
		}
		// A local plugin entry needs no npm pin; one beside it would load
		// the plugin twice.
		if localOpenCodePluginRE.Match(data) {
			if npmOpenCodePluginRE.Match(data) {
				return path, false, fmt.Errorf("%s isn't plain JSON, so shmem won't rewrite it; it loads shmem's plugin both from a local path and from npm, so remove the npm %q entry by hand", path, openCodePluginName)
			}
			return path, false, nil
		}
		hint := openCodePluginName
		if releaseVersionRE.MatchString(v) {
			hint += "@" + v
		}
		return path, false, fmt.Errorf("%s isn't plain JSON, so shmem won't rewrite it; set its shmem plugin entry to %q by hand", path, hint)
	}
	n := 0
	for _, p := range openCodePlugins(config) {
		if isShmemOpenCodePlugin(p) {
			n++
		}
	}
	if n == 0 {
		return path, false, nil
	}
	// Beside a local entry, the npm ones are only dropped: no spec is needed.
	spec := ""
	if !hasLocalShmemOpenCodePlugin(config) {
		spec = openCodePluginSpec(config, v)
		if n == 1 && slices.Contains(openCodePlugins(config), any(spec)) {
			return path, false, nil
		}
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
