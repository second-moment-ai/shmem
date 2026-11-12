package account

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// Claude Code lists every claude.ai connector it has seen under
// claudeAiMcpEverConnected in its global state file, by display name
// ("claude.ai shmem"), and names a connector's tools
// mcp__<display name, normalized>__<tool>. It has no per-connector
// switch in settings, but a whole-server rule in permissions.deny
// removes that server's tools from the model's context. So while this
// machine is signed in, where local shmem already syncs with the
// account, shmem denies each shmem connector and records which rules it
// wrote, so signing out removes those and never one the user wrote.

// ClaudeConfigDir is Claude Code's config directory: $CLAUDE_CONFIG_DIR,
// else ~/.claude. "" when there is no home directory.
func ClaudeConfigDir() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// ClaudeJSONPath is Claude Code's global state file: .claude.json inside
// $CLAUDE_CONFIG_DIR when that is set, else ~/.claude.json.
func ClaudeJSONPath() string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		return filepath.Join(v, ".claude.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude.json")
}

// maxClaudeJSONSize bounds the .claude.json read; Claude Code keeps
// per-project history there, so it can grow large.
const maxClaudeJSONSize = 32 << 20

// claudeAppPrefix starts the display name of every claude.ai connector.
const claudeAppPrefix = "claude.ai "

// IsShmemConnector reports whether a Claude Code server display name is
// a claude.ai connector to shmem: "claude.ai <name>" with "shmem" in
// the name, in any case.
func IsShmemConnector(displayName string) bool {
	lower := strings.ToLower(displayName)
	return strings.HasPrefix(lower, claudeAppPrefix) && strings.Contains(lower[len(claudeAppPrefix):], "shmem")
}

// DenyRule is the permissions.deny rule that removes a Claude Code MCP
// server's tools: mcp__<name>__*, with every character outside
// [A-Za-z0-9_-] in the name mapped to "_" as Claude Code does
// ("claude.ai shmem" is mcp__claude_ai_shmem__*).
func DenyRule(displayName string) string {
	var b strings.Builder
	for _, r := range displayName {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return "mcp__" + b.String() + "__*"
}

// connectorCache remembers the shmem connectors found in .claude.json,
// keyed by its size and modification time, so the commands and MCP
// answers that check for one read a small file instead of Claude Code's
// large one.
type connectorCache struct {
	Path       string    `json:"path"`
	ModTime    time.Time `json:"mtime"`
	Size       int64     `json:"size"`
	Connectors []string  `json:"connectors,omitempty"`
}

func connectorCachePath() string {
	return filepath.Join(projects.GetShmemRoot(), ".claude-app-cache.json")
}

// ShmemConnectors returns the display names of the claude.ai shmem
// connectors Claude Code has listed on this machine (nil when none).
func ShmemConnectors() []string {
	path := ClaudeJSONPath()
	if path == "" {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() > maxClaudeJSONSize {
		return nil
	}
	var cache connectorCache
	if readJSON(connectorCachePath(), &cache) == nil &&
		cache.Path == path && cache.Size == fi.Size() && cache.ModTime.Equal(fi.ModTime()) {
		return cache.Connectors
	}
	names := readShmemConnectors(path)
	_ = writeJSON(connectorCachePath(), connectorCache{Path: path, ModTime: fi.ModTime(), Size: fi.Size(), Connectors: names})
	return names
}

func readShmemConnectors(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		EverConnected []string `json:"claudeAiMcpEverConnected"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return nil
	}
	var out []string
	for _, name := range cfg.EverConnected {
		if IsShmemConnector(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// addedRules records the deny rules shmem wrote, and to which settings
// file, so RestoreConnectors removes exactly those.
type addedRules struct {
	Settings string   `json:"settings"`
	Rules    []string `json:"rules,omitempty"`
}

func addedRulesPath() string {
	return filepath.Join(projects.GetShmemRoot(), "claude-app-rules.json")
}

func loadAppState() addedRules {
	var a addedRules
	_ = readJSON(addedRulesPath(), &a)
	return a
}

// DisableConnectors denies each listed shmem connector in Claude Code's
// user settings, for a machine that is signed in. A rule shmem wrote
// before and the user has since removed stays removed: they turned the
// connector back on. It changes nothing when no connector is listed.
func DisableConnectors() error {
	if !coversConnector() {
		return nil
	}
	names := ShmemConnectors()
	if len(names) == 0 {
		return nil
	}
	dir := ClaudeConfigDir()
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, "settings.json")
	added := loadAppState()
	if added.Settings != "" && added.Settings != path {
		// The config dir moved since; the old rules belong to the old
		// file, and forgetting them would leave them there for good.
		if err := RestoreConnectors(); err != nil {
			return err
		}
		added = addedRules{}
	}
	settings, err := readSettings(path)
	if err != nil {
		return err
	}
	deny := denyList(settings)
	recorded := len(added.Rules)
	changed := false
	for _, name := range names {
		rule := DenyRule(name)
		if slices.Contains(deny, rule) || slices.Contains(added.Rules, rule) {
			continue
		}
		deny = append(deny, rule)
		added.Rules = append(added.Rules, rule)
		changed = true
	}
	if !changed {
		return nil
	}
	setDenyList(settings, deny)
	// Record before writing settings: a crash between the two leaves a
	// record of a rule that isn't there, which removal tolerates, never
	// a rule shmem wrote but forgot.
	added.Settings = path
	if err := writeJSON(addedRulesPath(), added); err != nil {
		return err
	}
	if err := writeSettings(path, settings); err != nil {
		// Unrecord the rules just added, or they would read as removed
		// by the user and never be written again.
		added.Rules = added.Rules[:recorded]
		_ = writeJSON(addedRulesPath(), added)
		return err
	}
	return nil
}

// RestoreConnectors removes the deny rules DisableConnectors wrote,
// leaving every other rule and setting as it is.
func RestoreConnectors() error {
	added := loadAppState()
	if len(added.Rules) == 0 {
		return nil
	}
	settings, err := readSettings(added.Settings)
	if err != nil {
		return err
	}
	deny := denyList(settings)
	kept := deny[:0:0]
	for _, rule := range deny {
		if !slices.Contains(added.Rules, rule) {
			kept = append(kept, rule)
		}
	}
	if len(kept) != len(deny) {
		setDenyList(settings, kept)
		if err := writeSettings(added.Settings, settings); err != nil {
			return err
		}
	}
	return os.Remove(addedRulesPath())
}

// SyncConnectors brings the connector rules in line with this machine's
// sign-in: denied while signed in, restored when not signed in. An
// ended session changes nothing; it is usually signed in again soon.
func SyncConnectors() error {
	r, ok := SignedInRemote()
	switch {
	case ok && r.SignedOut():
		return nil
	case !coversConnector():
		return RestoreConnectors()
	}
	return DisableConnectors()
}

// coversConnector reports whether this machine is signed in to the
// server a claude.ai shmem connector reaches, so local shmem covers it.
// Claude Code doesn't say where a connector points, so that is taken to
// be the default login server (loginServer); a machine signed in anywhere else leaves the
// connector on, since it reaches a different account.
func coversConnector() bool {
	r, ok := SignedInRemote()
	return ok && !r.SignedOut() && strings.EqualFold(remotes.Host(r.URL), remotes.Host(loginServer()))
}

// loginServer is the server shmem login signs in to by default:
// $SHMEM_LOGIN_SERVER, which an organization's installer sets, else the
// hosted server.
func loginServer() string {
	if s := strings.TrimSpace(os.Getenv("SHMEM_LOGIN_SERVER")); s != "" {
		return s
	}
	return login.DefaultServer
}

// connectorCheckEvery spaces out the capture hook's connector check.
const connectorCheckEvery = 24 * time.Hour

// DailyConnectorCheck runs SyncConnectors at most once per day, for the
// capture hook: a connector added after login (an organization's owner
// adding it, say) is turned off within a day. When not due it costs one
// stat.
func DailyConnectorCheck() {
	stamp := filepath.Join(projects.GetShmemRoot(), ".claude-app-check")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < connectorCheckEvery {
		return
	}
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		return // no root to stamp: not worth checking on every prompt
	}
	now := time.Now()
	_ = os.Chtimes(stamp, now, now)
	_ = SyncConnectors()
}

// readSettings reads a settings.json as a JSON object; a missing file
// is an empty one. A file that doesn't parse is an error, so it is never
// overwritten.
func readSettings(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	settings := map[string]any{}
	if len(bytes.TrimSpace(data)) == 0 {
		return settings, nil
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return settings, nil
}

// denyList returns settings' permissions.deny strings.
func denyList(settings map[string]any) []string {
	perms, _ := settings["permissions"].(map[string]any)
	raw, _ := perms["deny"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// setDenyList replaces permissions.deny, keeping the rest of
// permissions, and drops the key (and an emptied permissions) when no
// rule is left.
func setDenyList(settings map[string]any, deny []string) {
	perms, _ := settings["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	// Keep any non-string entries the file had; denyList skipped them.
	var keep []any
	if raw, ok := perms["deny"].([]any); ok {
		for _, v := range raw {
			if _, isString := v.(string); !isString {
				keep = append(keep, v)
			}
		}
	}
	for _, s := range deny {
		keep = append(keep, s)
	}
	if len(keep) == 0 {
		delete(perms, "deny")
	} else {
		perms["deny"] = keep
	}
	if len(perms) == 0 {
		delete(settings, "permissions")
	} else {
		settings["permissions"] = perms
	}
}

// writeSettings writes a settings.json the way shmem install does:
// two-space indent, through a temp file and a rename, keeping the
// file's mode.
func writeSettings(path string, settings map[string]any) error {
	// A settings.json linked from a dotfiles checkout stays a link: the
	// write goes to the file it points to.
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return writeFile(path, settings, mode)
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func writeJSON(path string, v any) error {
	return writeFile(path, v, 0o600)
}

func writeFile(path string, v any, mode os.FileMode) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
