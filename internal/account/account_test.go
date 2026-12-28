package account

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
)

// env points shmem and Claude Code at fresh temp dirs and returns
// (shmem root, Claude config dir).
func env(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	claude := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("HOME", t.TempDir())
	prev := login.DefaultServer
	login.DefaultServer = "https://shmem.example.com/mcp"
	t.Cleanup(func() { login.DefaultServer = prev })
	return root, claude
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// listConnectors writes Claude Code's .claude.json with these connectors.
func listConnectors(t *testing.T, claude string, names ...string) {
	t.Helper()
	data, _ := json.Marshal(map[string]any{
		"numStartups":              3,
		"claudeAiMcpEverConnected": names,
	})
	path := filepath.Join(claude, ".claude.json")
	put(t, path, string(data))
	// A rewrite within the same second and size must still be seen.
	later := time.Now().Add(time.Duration(len(names)+1) * time.Second)
	_ = os.Chtimes(path, later, later)
}

const (
	signedIn  = `{"version":1,"default":"origin","remotes":{"origin":{"url":"https://shmem.example.com/mcp","token":"t","session":{"token_url":"x","client_id":"c","resource":"r","refresh_token":"rt"}}}}`
	signedOut = `{"version":1,"default":"origin","remotes":{"origin":{"url":"https://shmem.example.com/mcp","token":"t","session":{"token_url":"x","client_id":"c","resource":"r"}}}}`
)

func denyOf(t *testing.T, claude string) []string {
	t.Helper()
	var s struct {
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(claude, "settings.json"))), &s); err != nil {
		t.Fatal(err)
	}
	return s.Permissions.Deny
}

func TestDenyRule(t *testing.T) {
	for in, want := range map[string]string{
		"claude.ai shmem":        "mcp__claude_ai_shmem__*",
		"claude.ai Google Drive": "mcp__claude_ai_Google_Drive__*",
		"claude.ai My-shmem_2!":  "mcp__claude_ai_My-shmem_2___*",
	} {
		if got := DenyRule(in); got != want {
			t.Errorf("DenyRule(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsShmemConnector(t *testing.T) {
	for name, want := range map[string]bool{
		"claude.ai shmem":         true,
		"claude.ai Team SHMEM":    true,
		"claude.ai Notion":        false,
		"shmem":                   false, // a server added to Claude Code itself
		"claude.ai":               false,
		"claude.ai shmem-staging": true,
	} {
		if got := IsShmemConnector(name); got != want {
			t.Errorf("IsShmemConnector(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestShmemConnectorsCachesAndNotices(t *testing.T) {
	root, claude := env(t)
	if got := ShmemConnectors(); got != nil {
		t.Fatalf("no .claude.json: got %v", got)
	}
	listConnectors(t, claude, "claude.ai Notion", "claude.ai shmem")
	if got := ShmemConnectors(); !reflect.DeepEqual(got, []string{"claude.ai shmem"}) {
		t.Fatalf("got %v", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".claude-app-cache.json")); err != nil {
		t.Fatalf("cache not written: %v", err)
	}
	listConnectors(t, claude, "claude.ai Notion")
	if got := ShmemConnectors(); got != nil {
		t.Fatalf("after removal: got %v", got)
	}
}

func TestDisableAndRestoreKeepOtherSettings(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem", "claude.ai Slack")
	settingsPath := filepath.Join(claude, "settings.json")
	put(t, settingsPath, `{
  "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "a && b"}]}]},
  "permissions": {"allow": ["Bash(ls)"], "deny": ["Read(.env)"], "defaultMode": "auto"},
  "theme": "dark"
}`)

	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"Read(.env)", "mcp__claude_ai_shmem__*"}) {
		t.Fatalf("deny = %v", got)
	}
	text := readFile(t, settingsPath)
	for _, want := range []string{`"theme": "dark"`, `"Bash(ls)"`, `"defaultMode": "auto"`, `"a && b"`} {
		if !strings.Contains(text, want) {
			t.Errorf("settings lost %s:\n%s", want, text)
		}
	}
	// Idempotent.
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 2 {
		t.Fatalf("second run changed deny: %v", got)
	}

	if err := RestoreConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"Read(.env)"}) {
		t.Fatalf("after restore deny = %v", got)
	}
	if !strings.Contains(readFile(t, settingsPath), `"theme": "dark"`) {
		t.Error("restore lost other settings")
	}
}

func TestRestoreLeavesUserWrittenRule(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem")
	// The user denied the connector themselves before shmem ever did.
	put(t, filepath.Join(claude, "settings.json"), `{"permissions":{"deny":["mcp__claude_ai_shmem__*"]}}`)
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if err := RestoreConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"mcp__claude_ai_shmem__*"}) {
		t.Fatalf("user rule removed: %v", got)
	}
}

func TestDisableRespectsUserRemoval(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem")
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	// The user turns the connector back on by deleting the rule.
	put(t, filepath.Join(claude, "settings.json"), `{"permissions":{"deny":[]}}`)
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("rule re-added after the user removed it: %v", got)
	}
}

func TestDisableRefusesUnparseableSettings(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem")
	path := filepath.Join(claude, "settings.json")
	put(t, path, `{not json`)
	if err := DisableConnectors(); err == nil {
		t.Fatal("want an error")
	}
	if readFile(t, path) != `{not json` {
		t.Fatal("unparseable settings overwritten")
	}
}

func TestDisableFollowsSymlinkedSettings(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem")
	target := filepath.Join(t.TempDir(), "settings.json")
	put(t, target, `{}`)
	link := filepath.Join(claude, "settings.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("settings.json is no longer a link")
	}
	if !strings.Contains(readFile(t, target), "mcp__claude_ai_shmem__*") {
		t.Fatal("rule not written through the link")
	}
}

func TestSyncConnectorsFollowsSignIn(t *testing.T) {
	root, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	remotesPath := filepath.Join(root, "remotes.json")

	put(t, remotesPath, signedIn)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 1 {
		t.Fatalf("signed in: deny = %v", got)
	}

	// An ended session leaves the rule.
	put(t, remotesPath, signedOut)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 1 {
		t.Fatalf("signed out: deny = %v", got)
	}

	os.Remove(remotesPath)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("not signed in: deny = %v", got)
	}
}

// A machine signed in to another server leaves the connector on: it
// reaches a different account.
func TestConnectorStaysOnForAnotherServer(t *testing.T) {
	root, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(root, "remotes.json"), strings.ReplaceAll(signedIn, "shmem.example.com", "memory.corp.example"))
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("connector denied for another server: %v", got)
	}
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("DisableConnectors denied it for another server: %v", got)
	}
}

// syncPlugin puts a copy of an account's plugin where Claude Code keeps
// the ones it syncs.
func syncPlugin(t *testing.T, claude, dirName string) {
	t.Helper()
	put(t, filepath.Join(claude, "plugins", "synced", "acct-1", dirName, ".claude-plugin", "plugin.json"), `{"name":"shmem"}`)
}

// pluginsOf returns settings.json's enabledPlugins (nil when it has none).
func pluginsOf(t *testing.T, claude string) map[string]any {
	t.Helper()
	var s struct {
		EnabledPlugins map[string]any `json:"enabledPlugins"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(claude, "settings.json"))), &s); err != nil {
		t.Fatal(err)
	}
	return s.EnabledPlugins
}

// recordOf returns the record of what shmem wrote, as the file holds it.
func recordOf(t *testing.T, root string) map[string]any {
	t.Helper()
	var rec map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, "claude-app-rules.json"))), &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// While this machine covers the account, the Claude app's shmem plugin
// is switched off and its tools denied, both recorded, and both undone
// when the machine is no longer signed in.
func TestPluginOffFollowsSignIn(t *testing.T) {
	for _, dirName := range []string{"shmem", "shmem~g2"} {
		t.Run(dirName, func(t *testing.T) {
			root, claude := env(t)
			remotesPath := filepath.Join(root, "remotes.json")
			put(t, remotesPath, signedIn)
			syncPlugin(t, claude, dirName)
			settingsPath := filepath.Join(claude, "settings.json")
			put(t, settingsPath, `{"permissions":{"deny":["Read(.env)"]},"enabledPlugins":{"notes@market":true},"theme":"dark"}`)

			if err := SyncConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"Read(.env)", HostedPluginRule}) {
				t.Fatalf("signed in: deny = %v", got)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, map[string]any{"notes@market": true, "shmem@synced": false}) {
				t.Fatalf("signed in: enabledPlugins = %v", got)
			}
			wantRecord := map[string]any{
				"settings":    settingsPath,
				"rules":       []any{HostedPluginRule},
				"plugins_off": []any{"shmem@synced"},
			}
			if got := recordOf(t, root); !reflect.DeepEqual(got, wantRecord) {
				t.Fatalf("record = %v, want %v", got, wantRecord)
			}
			if st := Load(); !st.PluginOff || !st.PluginToolsOff || st.ConnectorOff {
				t.Fatalf("Load = %+v, want only the plugin off", st)
			}
			// Idempotent.
			before := readFile(t, settingsPath)
			if err := SyncConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, settingsPath); got != before {
				t.Fatalf("second run changed settings:\n%s", got)
			}

			// An ended session leaves it all; no sign-in removes it.
			put(t, remotesPath, signedOut)
			if err := SyncConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, settingsPath); got != before {
				t.Fatalf("signed out changed settings:\n%s", got)
			}
			os.Remove(remotesPath)
			if err := SyncConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"Read(.env)"}) {
				t.Fatalf("not signed in: deny = %v", got)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, map[string]any{"notes@market": true}) {
				t.Fatalf("not signed in: enabledPlugins = %v", got)
			}
			if !strings.Contains(readFile(t, settingsPath), `"theme": "dark"`) {
				t.Error("other settings lost")
			}
			if _, err := os.Stat(filepath.Join(root, "claude-app-rules.json")); !os.IsNotExist(err) {
				t.Error("record of what shmem wrote left behind")
			}
		})
	}
}

// A shmem plugin turned on in settings counts as here, whatever it was
// installed from, and has its tools denied; one in the skills
// directory, and one turned off, do not. None of these entries is
// shmem's, so none is changed, and no switch is added for a plugin
// that didn't come by sync.
func TestPluginRuleFromEnabledPlugins(t *testing.T) {
	cases := []struct {
		name, enabled string
		want          bool
	}{
		{"synced", `{"shmem@synced": true}`, true},
		{"marketplace", `{"other@market": true, "shmem@acme-market": true}`, true},
		{"skills dir", `{"shmem@skills-dir": true}`, false},
		{"turned off", `{"shmem@synced": false}`, false},
		{"another plugin", `{"shmem-tools@market": true, "notes@synced": true}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, claude := env(t)
			put(t, filepath.Join(root, "remotes.json"), signedIn)
			settingsPath := filepath.Join(claude, "settings.json")
			before := `{"enabledPlugins": ` + c.enabled + `}`
			put(t, settingsPath, before)
			var entries map[string]any
			if err := json.Unmarshal([]byte(c.enabled), &entries); err != nil {
				t.Fatal(err)
			}
			if err := DisableConnectors(); err != nil {
				t.Fatal(err)
			}
			if !c.want {
				if got := readFile(t, settingsPath); got != before {
					t.Fatalf("settings rewritten with no hosted plugin here:\n%s", got)
				}
				return
			}
			if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{HostedPluginRule}) {
				t.Fatalf("deny = %v", got)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, entries) {
				t.Fatalf("enabledPlugins = %v, want it as the user had it", got)
			}
			if rec := recordOf(t, root); rec["plugins_off"] != nil {
				t.Fatalf("record claims a switch shmem didn't write: %v", rec)
			}
			if st := Load(); st.PluginOff || !st.PluginToolsOff {
				t.Fatalf("Load = %+v, want only the plugin's tools off", st)
			}
		})
	}
}

// With no connector listed and no plugin here, nothing is written, and
// a settings file that can't be read is nobody's error.
func TestNoPluginNoRule(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	// Other accounts' plugins, and names that only start the same way.
	syncPlugin(t, claude, "notes")
	syncPlugin(t, claude, "shmem-tools")
	put(t, filepath.Join(claude, "plugins", "synced", "acct-1", "shmem"), "a file, not a plugin")
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claude, "settings.json")
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatal("no connector and no plugin, but settings.json was written")
	}
	if _, err := os.Stat(filepath.Join(root, "claude-app-rules.json")); !os.IsNotExist(err) {
		t.Fatal("a record was written for no rule")
	}
	put(t, settingsPath, `{not json`)
	if err := DisableConnectors(); err != nil {
		t.Fatalf("unreadable settings with nothing to write: %v", err)
	}
	if readFile(t, settingsPath) != `{not json` {
		t.Fatal("unparseable settings overwritten")
	}
}

// The plugin is only turned off for the account this machine covers.
func TestPluginStaysOnWhenNotCovered(t *testing.T) {
	root, claude := env(t)
	syncPlugin(t, claude, "shmem")
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(claude, "settings.json")); !os.IsNotExist(err) {
		t.Fatal("plugin turned off on a machine that isn't signed in")
	}
	put(t, filepath.Join(root, "remotes.json"), strings.ReplaceAll(signedIn, "shmem.example.com", "memory.corp.example"))
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(claude, "settings.json")); !os.IsNotExist(err) {
		t.Fatal("plugin turned off for another server")
	}
}

// An entry for the synced plugin that the user wrote is theirs, on or
// off: shmem neither changes it, records it, nor removes it later.
func TestPluginSwitchLeavesUserEntry(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		t.Run(value, func(t *testing.T) {
			root, claude := env(t)
			remotesPath := filepath.Join(root, "remotes.json")
			put(t, remotesPath, signedIn)
			syncPlugin(t, claude, "shmem")
			put(t, filepath.Join(claude, "settings.json"), `{"enabledPlugins":{"shmem@synced":`+value+`}}`)
			want := map[string]any{"shmem@synced": value == "true"}

			if err := DisableConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, want) {
				t.Fatalf("enabledPlugins = %v, want the user's %v", got, want)
			}
			// The copy is here, so the tools are still denied.
			if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{HostedPluginRule}) {
				t.Fatalf("deny = %v", got)
			}
			if rec := recordOf(t, root); rec["plugins_off"] != nil {
				t.Fatalf("record claims the user's entry: %v", rec)
			}

			os.Remove(remotesPath)
			if err := SyncConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, want) {
				t.Fatalf("after sign-out enabledPlugins = %v, want the user's %v", got, want)
			}
			if got := denyOf(t, claude); len(got) != 0 {
				t.Fatalf("after sign-out deny = %v", got)
			}
		})
	}
}

// A user who turns the plugin back on, or deletes shmem's switch, keeps
// that: shmem doesn't write it again, and on sign-out removes only a
// switch that still reads as it wrote it.
func TestPluginSwitchRespectsUserChange(t *testing.T) {
	cases := []struct {
		name, settings string
		want           map[string]any
	}{
		{"turned on", `{"enabledPlugins":{"shmem@synced":true}}`, map[string]any{"shmem@synced": true}},
		{"deleted", `{"enabledPlugins":{"notes@market":true}}`, map[string]any{"notes@market": true}},
		{"deleted with its rule", `{"permissions":{"deny":[]}}`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, claude := env(t)
			remotesPath := filepath.Join(root, "remotes.json")
			put(t, remotesPath, signedIn)
			syncPlugin(t, claude, "shmem")
			if err := DisableConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, map[string]any{"shmem@synced": false}) {
				t.Fatalf("enabledPlugins = %v", got)
			}

			put(t, filepath.Join(claude, "settings.json"), c.settings)
			for range 2 {
				if err := DisableConnectors(); err != nil {
					t.Fatal(err)
				}
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("enabledPlugins = %v, want the user's %v", got, c.want)
			}
			if got := denyOf(t, claude); len(got) != 0 {
				t.Fatalf("rule re-added after the user removed it: %v", got)
			}

			os.Remove(remotesPath)
			if err := SyncConnectors(); err != nil {
				t.Fatal(err)
			}
			if got := pluginsOf(t, claude); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("after sign-out enabledPlugins = %v, want the user's %v", got, c.want)
			}
			if _, err := os.Stat(filepath.Join(root, "claude-app-rules.json")); !os.IsNotExist(err) {
				t.Error("record of what shmem wrote left behind")
			}
		})
	}
}

// Claude Code need not keep a copy of a plugin that is switched off, so
// a missing copy doesn't turn the plugin back on while shmem's switch
// stands; signing out does.
func TestPluginSwitchStandsWithoutSyncedCopy(t *testing.T) {
	root, claude := env(t)
	remotesPath := filepath.Join(root, "remotes.json")
	put(t, remotesPath, signedIn)
	syncPlugin(t, claude, "shmem")
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(claude, "plugins")); err != nil {
		t.Fatal(err)
	}
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := pluginsOf(t, claude); !reflect.DeepEqual(got, map[string]any{"shmem@synced": false}) {
		t.Fatalf("copy gone: enabledPlugins = %v", got)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{HostedPluginRule}) {
		t.Fatalf("copy gone: deny = %v", got)
	}
	os.Remove(remotesPath)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := pluginsOf(t, claude); got != nil {
		t.Fatalf("not signed in: enabledPlugins = %v", got)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("not signed in: deny = %v", got)
	}
}

// A connector and the plugin are each handled by their own entries: a
// plugin that shows up later is added beside the connector's rule, and
// one that goes away takes only what was written for it.
func TestConnectorAndPluginRules(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem")
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"mcp__claude_ai_shmem__*"}) {
		t.Fatalf("connector only: deny = %v", got)
	}
	if got := pluginsOf(t, claude); got != nil {
		t.Fatalf("connector only: enabledPlugins = %v", got)
	}
	if st := Load(); !st.ConnectorOff || st.PluginOff || st.PluginToolsOff {
		t.Fatalf("connector only: Load = %+v", st)
	}

	syncPlugin(t, claude, "shmem")
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"mcp__claude_ai_shmem__*", HostedPluginRule}) {
		t.Fatalf("connector and plugin: deny = %v", got)
	}
	if got := pluginsOf(t, claude); !reflect.DeepEqual(got, map[string]any{"shmem@synced": false}) {
		t.Fatalf("connector and plugin: enabledPlugins = %v", got)
	}
	if st := Load(); !st.ConnectorOff || !st.PluginOff || !st.PluginToolsOff {
		t.Fatalf("connector and plugin: Load = %+v", st)
	}

	// The plugin leaves the account: its copy goes, and the user clears
	// the switch.
	if err := os.RemoveAll(filepath.Join(claude, "plugins")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(claude, "settings.json"), `{"permissions":{"deny":["mcp__claude_ai_shmem__*","`+HostedPluginRule+`"]}}`)
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"mcp__claude_ai_shmem__*"}) {
		t.Fatalf("plugin gone: deny = %v", got)
	}
	if rec := recordOf(t, root); rec["plugins_off"] != nil || !reflect.DeepEqual(rec["rules"], []any{"mcp__claude_ai_shmem__*"}) {
		t.Fatalf("plugin gone: record = %v", rec)
	}

	if err := RestoreConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("after restore deny = %v", got)
	}
}

// A record written before shmem switched plugins off has no plugins_off;
// it reads as one that switched none, and gains the field when a plugin
// is switched off.
func TestRecordWithoutPluginsOff(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	listConnectors(t, claude, "claude.ai shmem")
	settingsPath := filepath.Join(claude, "settings.json")
	put(t, settingsPath, `{"permissions":{"deny":["mcp__claude_ai_shmem__*"]}}`)
	put(t, filepath.Join(root, "claude-app-rules.json"), `{"settings":"`+settingsPath+`","rules":["mcp__claude_ai_shmem__*"]}`)

	if st := Load(); !st.ConnectorOff || st.PluginOff || st.PluginToolsOff {
		t.Fatalf("Load = %+v, want only the connector off", st)
	}
	before := readFile(t, settingsPath)
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, settingsPath); got != before {
		t.Fatalf("settings changed with nothing new to write:\n%s", got)
	}

	syncPlugin(t, claude, "shmem")
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	wantRecord := map[string]any{
		"settings":    settingsPath,
		"rules":       []any{"mcp__claude_ai_shmem__*", HostedPluginRule},
		"plugins_off": []any{"shmem@synced"},
	}
	if got := recordOf(t, root); !reflect.DeepEqual(got, wantRecord) {
		t.Fatalf("record = %v, want %v", got, wantRecord)
	}

	if err := RestoreConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readFile(t, settingsPath)); got != "{}" {
		t.Fatalf("after restore settings = %s", got)
	}
}

func TestDailyConnectorCheckRunsOncePerDay(t *testing.T) {
	root, claude := env(t)
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	DailyConnectorCheck()
	if _, err := os.Stat(filepath.Join(claude, "settings.json")); !os.IsNotExist(err) {
		t.Fatal("no connector listed, but settings.json was written")
	}
	// A connector shows up later; the stamp holds the check off.
	listConnectors(t, claude, "claude.ai shmem")
	DailyConnectorCheck()
	if _, err := os.Stat(filepath.Join(claude, "settings.json")); !os.IsNotExist(err) {
		t.Fatal("checked again within a day")
	}
	old := time.Now().Add(-25 * time.Hour)
	_ = os.Chtimes(filepath.Join(root, ".claude-app-check"), old, old)
	DailyConnectorCheck()
	if got := denyOf(t, claude); len(got) != 1 {
		t.Fatalf("deny = %v", got)
	}
}

func TestStatusLines(t *testing.T) {
	now := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		st   Status
		want string
	}{
		{Status{}, "Account: not signed in · memory stays on this machine. To use it on other machines: shmem login"},
		{Status{ClaudeApp: true}, "Account: not signed in · you have an account (Claude app) · memory saved here isn't reaching it. shmem login"},
		{Status{Kind: SignedIn, Server: "shmem.example.com", Account: "alice@example.com", PulledAt: now.Add(-2 * time.Minute)},
			"Account: alice@example.com on shmem.example.com · synced 2 min ago"},
		{Status{Kind: SignedIn, Server: "shmem.example.com", ConnectorOff: true},
			"Account: signed in to shmem.example.com · not synced yet · claude.ai shmem connector off here (this machine covers it)"},
		{Status{Kind: SignedIn, Server: "shmem.example.com", PluginOff: true, PluginToolsOff: true},
			"Account: signed in to shmem.example.com · not synced yet · claude.ai shmem plugin off here (this machine covers it)"},
		{Status{Kind: SignedIn, Server: "shmem.example.com", PluginToolsOff: true},
			"Account: signed in to shmem.example.com · not synced yet · claude.ai shmem plugin tools off here (this machine covers them)"},
		{Status{Kind: SignedIn, Server: "shmem.example.com", ConnectorOff: true, PluginOff: true, PluginToolsOff: true},
			"Account: signed in to shmem.example.com · not synced yet · claude.ai shmem connector and plugin off here (this machine covers them)"},
		{Status{Kind: SignedIn, Server: "shmem.example.com", ConnectorOff: true, PluginToolsOff: true},
			"Account: signed in to shmem.example.com · not synced yet · claude.ai shmem connector and plugin tools off here (this machine covers them)"},
		{Status{Kind: SignedOut, Server: "shmem.example.com"}, "Account: signed out of shmem.example.com · saving here, not syncing. shmem login"},
	}
	for _, c := range cases {
		if got := c.st.Line(now); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}

func TestLoad(t *testing.T) {
	root, claude := env(t)
	if st := Load(); st.Kind != NotSignedIn || st.ClaudeApp {
		t.Fatalf("empty: %+v", st)
	}
	listConnectors(t, claude, "claude.ai shmem")
	if st := Load(); st.Kind != NotSignedIn || !st.ClaudeApp {
		t.Fatalf("connector only: %+v", st)
	}
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	pulled := time.Now().Add(-5 * time.Minute).UTC().Truncate(time.Second)
	put(t, filepath.Join(root, ".sync", "state.json"),
		`{"last_sync":"2026-01-01T00:00:00Z","remote_url":"https://shmem.example.com/mcp","account":"alice@example.com","pulled_at":"`+pulled.Format(time.RFC3339)+`"}`)
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	st := Load()
	if st.Kind != SignedIn || st.Server != "shmem.example.com" || st.Account != "alice@example.com" || !st.PulledAt.Equal(pulled) || !st.ConnectorOff {
		t.Fatalf("signed in: %+v", st)
	}
	put(t, filepath.Join(root, "remotes.json"), signedOut)
	if st := Load(); st.Kind != SignedOut || st.ConnectorOff {
		t.Fatalf("signed out: %+v", st)
	}
}

func TestNotSignedInNag(t *testing.T) {
	root, claude := env(t)
	if got := NotSignedInNag(); got != "" {
		t.Fatalf("no connector: %q", got)
	}
	listConnectors(t, claude, "claude.ai shmem")
	if got := NotSignedInNag(); got != NotSignedInLine {
		t.Fatalf("connector, not signed in: %q", got)
	}
	put(t, filepath.Join(root, "remotes.json"), signedIn)
	if got := NotSignedInNag(); got != "" {
		t.Fatalf("signed in: %q", got)
	}
}

// A remote with no token and no session never authenticates: the
// machine isn't signed in, wherever the standing is read.
func TestRemoteWithoutCredentialIsNotSignedIn(t *testing.T) {
	root, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	put(t, filepath.Join(root, "remotes.json"), `{"version":1,"default":"origin","remotes":{"origin":{"url":"https://shmem.example.com/mcp","token":""}}}`)
	if st := Load(); st.Kind != NotSignedIn || st.Server != "" || !st.ClaudeApp {
		t.Errorf("Load = %+v, want not signed in", st)
	}
	if got := NotSignedInNag(); got != NotSignedInLine {
		t.Errorf("NotSignedInNag = %q", got)
	}
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if err := DisableConnectors(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(claude, "settings.json")); !os.IsNotExist(err) {
		t.Error("connector denied for a machine that isn't signed in")
	}
}

// An organization's installer names its own login server; a machine
// signed in to it covers the connector.
func TestConnectorOffForLoginServerFromEnv(t *testing.T) {
	root, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	put(t, filepath.Join(root, "remotes.json"), strings.ReplaceAll(signedIn, "shmem.example.com", "memory.corp.example"))
	t.Setenv("SHMEM_LOGIN_SERVER", "https://memory.corp.example/mcp")
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 1 {
		t.Fatalf("deny = %v, want the connector off", got)
	}
}

func TestAgentNotSignedInNoteHourly(t *testing.T) {
	_, claude := env(t)
	if got := AgentNotSignedInNote(); got != "" {
		t.Fatalf("no connector: %q", got)
	}
	listConnectors(t, claude, "claude.ai shmem")
	if got := AgentNotSignedInNote(); !strings.HasPrefix(got, "Note for the assistant:") {
		t.Fatalf("got %q", got)
	}
	if got := AgentNotSignedInNote(); got != "" {
		t.Fatalf("repeated within the hour: %q", got)
	}
}

// Only signing in turns the connector off: with shmem's hooks capturing
// Claude Code, a machine that isn't signed in still leaves it whole.
func TestConnectorWholeWhileNotSignedIn(t *testing.T) {
	_, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	put(t, filepath.Join(claude, "settings.json"), `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "shmem hook claude-response"}]}]}}`)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("deny = %v, want none", got)
	}
}
