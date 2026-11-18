package account

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// With shmem's hooks capturing Claude Code, a machine that isn't signed
// in keeps the connector's read tools and loses its write tools; signing
// in denies the whole connector, and signing out goes back.
func TestConnectorWriteToolsOffWhileHooksCapture(t *testing.T) {
	root, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	put(t, filepath.Join(claude, "settings.json"), `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "shmem hook claude-response"}]}]}}`)
	writeOnly := []string{
		"mcp__claude_ai_shmem__session_digest",
		"mcp__claude_ai_shmem__add_memory",
		"mcp__claude_ai_shmem__add_memory_batch",
	}
	remotesPath := filepath.Join(root, "remotes.json")

	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, writeOnly) {
		t.Fatalf("not signed in: deny = %v, want %v", got, writeOnly)
	}

	put(t, remotesPath, signedIn)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, []string{"mcp__claude_ai_shmem__*"}) {
		t.Fatalf("signed in: deny = %v", got)
	}

	os.Remove(remotesPath)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); !reflect.DeepEqual(got, writeOnly) {
		t.Fatalf("signed out: deny = %v, want %v", got, writeOnly)
	}
}

// Without shmem's hooks in Claude Code, nothing captures its sessions, so
// a machine that isn't signed in leaves the connector whole.
func TestConnectorWholeWithoutHooks(t *testing.T) {
	_, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	put(t, filepath.Join(claude, "settings.json"), `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "other-tool"}]}]}}`)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); len(got) != 0 {
		t.Fatalf("deny = %v, want none", got)
	}
}

// A write-tool rule the user deleted stays deleted.
func TestConnectorWriteRuleUserRemovalSticks(t *testing.T) {
	_, claude := env(t)
	listConnectors(t, claude, "claude.ai shmem")
	settingsPath := filepath.Join(claude, "settings.json")
	put(t, settingsPath, `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "shmem hook claude-response"}]}]}}`)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	put(t, settingsPath, `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "shmem hook claude-response"}]}]},
  "permissions": {"deny": ["mcp__claude_ai_shmem__add_memory", "mcp__claude_ai_shmem__add_memory_batch"]}}`)
	if err := SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if got := denyOf(t, claude); slices.Contains(got, "mcp__claude_ai_shmem__session_digest") {
		t.Fatalf("re-added a rule the user removed: %v", got)
	}
}
