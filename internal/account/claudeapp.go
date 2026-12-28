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
)

// Claude Code lists every claude.ai connector it has seen under
// claudeAiMcpEverConnected in its global state file, by display name
// ("claude.ai shmem"), and names a connector's tools
// mcp__<display name, normalized>__<tool>. It has no per-connector
// switch in settings, but permissions.deny removes a whole server's
// tools from the model's context. So while this machine is signed in,
// where local shmem already syncs with the account, shmem denies every
// tool of each shmem connector. It records which rules it wrote, so it
// removes those and never one the user wrote.
//
// The Claude app's shmem plugin is handled alongside. An account's
// plugins sync into Claude Code, and the plugin brings a skill written
// for an app with no local shmem and its own server to the same
// account, whose tools Claude Code names mcp__plugin_shmem_shmem__<tool>.
// While this machine covers the account and the plugin is here, shmem
// turns the plugin off (enabledPlugins "shmem@synced": false), so that
// neither loads, and denies the server's tools as well: a plugin an
// organization requires ignores the switch, and the deny rule still
// holds. The switch is recorded like the rules, and an entry the user
// wrote, or changed after shmem wrote it, is theirs and stays.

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
	return mcpPrefix(displayName) + "*"
}

func mcpPrefix(displayName string) string {
	var b strings.Builder
	for _, r := range displayName {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return "mcp__" + b.String() + "__"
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

// HostedPluginRule is the permissions.deny rule that removes the tools
// of the Claude app's shmem plugin: the server named "shmem" in the
// plugin named "shmem".
const HostedPluginRule = "mcp__plugin_shmem_shmem__*"

// hostedPluginName is the Claude app's shmem plugin. hostedPluginKey is
// its key in settings' enabledPlugins once Claude Code has synced it
// from the account, and localPluginKey that of a plugin of the same
// name in Claude Code's skills directory, which is this machine's own
// and no sign of the hosted one.
const (
	hostedPluginName = "shmem"
	hostedPluginKey  = hostedPluginName + "@synced"
	localPluginKey   = hostedPluginName + "@skills-dir"
)

// hostedPluginSynced reports whether Claude Code holds a copy of the
// account's shmem plugin: a directory named shmem, or shmem~<suffix>,
// in plugins/synced/<account>/ under its config directory.
func hostedPluginSynced(configDir string) bool {
	buckets, err := os.ReadDir(filepath.Join(configDir, "plugins", "synced"))
	if err != nil {
		return false
	}
	for _, bucket := range buckets {
		if !bucket.IsDir() {
			continue
		}
		plugins, err := os.ReadDir(filepath.Join(configDir, "plugins", "synced", bucket.Name()))
		if err != nil {
			continue
		}
		for _, p := range plugins {
			name, _, _ := strings.Cut(p.Name(), "~")
			if p.IsDir() && name == hostedPluginName {
				return true
			}
		}
	}
	return false
}

// hostedPluginEnabled reports whether settings turn on a shmem plugin
// from anywhere but the skills directory: an enabledPlugins key
// shmem@<source> that isn't set to false.
func hostedPluginEnabled(settings map[string]any) bool {
	enabled, _ := settings["enabledPlugins"].(map[string]any)
	for key, v := range enabled {
		if !strings.HasPrefix(key, hostedPluginName+"@") || key == localPluginKey {
			continue
		}
		if on, isBool := v.(bool); isBool && !on {
			continue
		}
		return true
	}
	return false
}

// pluginSwitchedOff reports whether settings' enabledPlugins holds key
// set to false.
func pluginSwitchedOff(settings map[string]any, key string) bool {
	enabled, _ := settings["enabledPlugins"].(map[string]any)
	on, isBool := enabled[key].(bool)
	return isBool && !on
}

// hasPluginEntry reports whether settings' enabledPlugins holds key,
// whatever its value.
func hasPluginEntry(settings map[string]any, key string) bool {
	enabled, _ := settings["enabledPlugins"].(map[string]any)
	_, ok := enabled[key]
	return ok
}

// switchPluginOff sets enabledPlugins[key] to false, keeping the other
// entries.
func switchPluginOff(settings map[string]any, key string) {
	enabled, _ := settings["enabledPlugins"].(map[string]any)
	if enabled == nil {
		enabled = map[string]any{}
	}
	enabled[key] = false
	settings["enabledPlugins"] = enabled
}

// dropPluginEntry removes enabledPlugins[key], and an enabledPlugins
// that leaves empty.
func dropPluginEntry(settings map[string]any, key string) {
	enabled, _ := settings["enabledPlugins"].(map[string]any)
	delete(enabled, key)
	if len(enabled) == 0 {
		delete(settings, "enabledPlugins")
	}
}

// addedRules records what shmem wrote to Claude Code's settings, and to
// which settings file, so RestoreConnectors removes exactly that: the
// deny rules, and the enabledPlugins keys it set to false. A record
// from before shmem switched plugins off has no plugins_off.
type addedRules struct {
	Settings   string   `json:"settings"`
	Rules      []string `json:"rules,omitempty"`
	PluginsOff []string `json:"plugins_off,omitempty"`
}

func (a addedRules) empty() bool { return len(a.Rules) == 0 && len(a.PluginsOff) == 0 }

func (a addedRules) clone() addedRules {
	return addedRules{Settings: a.Settings, Rules: slices.Clone(a.Rules), PluginsOff: slices.Clone(a.PluginsOff)}
}

// standingSwitchOff reports whether a plugin switch-off shmem wrote is
// still in settings as written. While one is, the plugin counts as
// here: Claude Code need not keep a copy of a plugin that is off, and
// taking that for the plugin having gone would turn it back on.
func (a addedRules) standingSwitchOff(settings map[string]any) bool {
	for _, key := range a.PluginsOff {
		if pluginSwitchedOff(settings, key) {
			return true
		}
	}
	return false
}

func addedRulesPath() string {
	return filepath.Join(projects.GetShmemRoot(), "claude-app-rules.json")
}

func loadAppState() addedRules {
	var a addedRules
	_ = readJSON(addedRulesPath(), &a)
	return a
}

// DisableConnectors brings Claude Code's settings in line with this
// machine: every tool of each listed shmem connector, and of the Claude
// app's shmem plugin when it is here, denied while signed in, and that
// plugin switched off; none of it otherwise. A rule shmem wrote before
// and the user has since removed stays removed: they turned the tools
// back on. The same goes for the plugin's switch: one the user wrote is
// never touched, and one shmem wrote that the user changed or removed
// is left as they have it. It changes nothing when no connector is
// listed, no plugin is here and shmem wrote nothing.
func DisableConnectors() error {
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
	names := ShmemConnectors()
	synced := hostedPluginSynced(dir)
	settings, err := readSettings(path)
	if err != nil {
		if len(names) == 0 && !synced && added.empty() {
			// Nothing readable calls for a change, so there is nothing
			// to write and the file is not this function's to report on.
			return nil
		}
		return err
	}
	synced = synced || added.standingSwitchOff(settings)
	plugin := synced || hostedPluginEnabled(settings)
	if len(names) == 0 && !plugin && added.empty() {
		return nil
	}
	want := wantedRules(names, plugin)
	wantOff := wantedPluginsOff(synced)
	before := added.clone()
	deny := denyList(settings)
	changed := false
	var kept []string
	for _, rule := range added.Rules {
		if slices.Contains(want, rule) {
			kept = append(kept, rule)
			continue
		}
		if i := slices.Index(deny, rule); i >= 0 {
			deny = slices.Delete(deny, i, i+1)
		}
		changed = true
	}
	added.Rules = kept
	for _, rule := range want {
		if slices.Contains(deny, rule) || slices.Contains(added.Rules, rule) {
			continue
		}
		deny = append(deny, rule)
		added.Rules = append(added.Rules, rule)
		changed = true
	}
	setDenyList(settings, deny)

	var keptOff []string
	for _, key := range added.PluginsOff {
		if slices.Contains(wantOff, key) {
			keptOff = append(keptOff, key)
			continue
		}
		// Only the switch as shmem wrote it goes: one the user has
		// since turned on is theirs.
		if pluginSwitchedOff(settings, key) {
			dropPluginEntry(settings, key)
		}
		changed = true
	}
	added.PluginsOff = keptOff
	for _, key := range wantOff {
		// A recorded key is shmem's switch, standing or changed by the
		// user since; any other entry for the plugin is the user's own.
		// Neither is written again.
		if slices.Contains(added.PluginsOff, key) || hasPluginEntry(settings, key) {
			continue
		}
		switchPluginOff(settings, key)
		added.PluginsOff = append(added.PluginsOff, key)
		changed = true
	}
	if !changed {
		return nil
	}
	// Record before writing settings: a crash between the two leaves a
	// record of a rule that isn't there, which removal tolerates, never
	// a rule shmem wrote but forgot.
	added.Settings = path
	if err := writeJSON(addedRulesPath(), mergeRecords(before, added)); err != nil {
		return err
	}
	if err := writeSettings(path, settings); err != nil {
		// Put the record back as it was, or rules just added would read
		// as removed by the user and never be written again.
		_ = writeJSON(addedRulesPath(), before)
		return err
	}
	if added.empty() {
		return os.Remove(addedRulesPath())
	}
	return writeJSON(addedRulesPath(), added)
}

// mergeRecords is the record to hold while settings are written: every
// rule and plugin switch either version has, so neither one being
// removed nor one being added can be lost to a crash.
func mergeRecords(before, after addedRules) addedRules {
	out := after.clone()
	for _, rule := range before.Rules {
		if !slices.Contains(out.Rules, rule) {
			out.Rules = append(out.Rules, rule)
		}
	}
	for _, key := range before.PluginsOff {
		if !slices.Contains(out.PluginsOff, key) {
			out.PluginsOff = append(out.PluginsOff, key)
		}
	}
	return out
}

// wantedRules are the deny rules this machine's state calls for: one
// per connector, and the plugin's when plugin is set.
func wantedRules(names []string, plugin bool) []string {
	if !coversConnector() {
		return nil
	}
	want := make([]string, 0, len(names)+1)
	for _, name := range names {
		want = append(want, DenyRule(name))
	}
	if plugin {
		want = append(want, HostedPluginRule)
	}
	return want
}

// wantedPluginsOff are the enabledPlugins keys this machine's state
// calls for switching off: the synced shmem plugin's when synced is
// set. A shmem plugin installed from elsewhere has another key, and
// only its tools are denied.
func wantedPluginsOff(synced bool) []string {
	if !synced || !coversConnector() {
		return nil
	}
	return []string{hostedPluginKey}
}

// RestoreConnectors removes every deny rule DisableConnectors wrote,
// and each plugin switch it wrote that still reads false, leaving every
// other rule and setting as it is.
func RestoreConnectors() error {
	added := loadAppState()
	if added.empty() {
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
	changed := len(kept) != len(deny)
	if changed {
		setDenyList(settings, kept)
	}
	for _, key := range added.PluginsOff {
		if pluginSwitchedOff(settings, key) {
			dropPluginEntry(settings, key)
			changed = true
		}
	}
	if changed {
		if err := writeSettings(added.Settings, settings); err != nil {
			return err
		}
	}
	return os.Remove(addedRulesPath())
}

// SyncConnectors brings the connector rules and the plugin's switch in
// line with this machine's sign-in (DisableConnectors). An ended session changes
// nothing; it is usually signed in again soon.
func SyncConnectors() error {
	if r, ok := SignedInRemote(); ok && r.SignedOut() {
		return nil
	}
	return DisableConnectors()
}

// coversConnector reports whether this machine is signed in to the
// server a claude.ai shmem connector or plugin reaches, so local shmem
// covers it. Claude Code doesn't say where either points, so that is
// taken to be the default login server (LoginServer); a machine signed
// in anywhere else leaves them on, since they reach a different account.
func coversConnector() bool {
	r, ok := SignedInRemote()
	return ok && !r.SignedOut() && strings.EqualFold(login.HostOf(r.URL), login.HostOf(LoginServer()))
}

// LoginServerEnv names the server a machine with no remote signs in to
// by default, for installers that set up machines for one server.
const LoginServerEnv = "SHMEM_LOGIN_SERVER"

// LoginServer is the server shmem login signs in to by default:
// $SHMEM_LOGIN_SERVER, which an organization's installer sets, else the
// hosted server.
func LoginServer() string {
	if s := strings.TrimSpace(os.Getenv(LoginServerEnv)); s != "" {
		return s
	}
	return login.DefaultServer
}

// connectorCheckEvery spaces out the capture hook's connector check.
const connectorCheckEvery = 24 * time.Hour

// DailyConnectorCheck runs SyncConnectors at most once per day, for the
// capture hook: a connector or plugin added after login (an
// organization's owner adding it, say) is turned off within a day. When
// not due it costs one stat.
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
func denyList(settings map[string]any) []string { return permList(settings, "deny") }

// setDenyList replaces permissions.deny; see setPermList.
func setDenyList(settings map[string]any, deny []string) { setPermList(settings, "deny", deny) }

// permList returns the strings in settings' permissions.<key>.
func permList(settings map[string]any, key string) []string {
	perms, _ := settings["permissions"].(map[string]any)
	raw, _ := perms[key].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// setPermList replaces permissions.<key>, keeping the rest of
// permissions, and drops the key (and an emptied permissions) when no
// rule is left.
func setPermList(settings map[string]any, key string, rules []string) {
	perms, _ := settings["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	// Keep any non-string entries the file had; permList skipped them.
	var keep []any
	if raw, ok := perms[key].([]any); ok {
		for _, v := range raw {
			if _, isString := v.(string); !isString {
				keep = append(keep, v)
			}
		}
	}
	for _, s := range rules {
		keep = append(keep, s)
	}
	if len(keep) == 0 {
		delete(perms, key)
	} else {
		perms[key] = keep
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
