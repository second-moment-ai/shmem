package account

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func allowOf(t *testing.T, claude string) []string {
	t.Helper()
	var s struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(claude, "settings.json"))), &s); err != nil {
		t.Fatal(err)
	}
	return s.Permissions.Allow
}

func TestAllowRulesLeaveSharingAndDeleteUnderReview(t *testing.T) {
	rules := AllowRules()
	for _, want := range []string{"mcp__shmem__add_memory", "mcp__shmem__ask_memory", "mcp__shmem__recall_memory", "Bash(shmem ask:*)"} {
		if !slices.Contains(rules, want) {
			t.Errorf("AllowRules lacks %s: %v", want, rules)
		}
	}
	for _, rule := range rules {
		for _, never := range []string{"share", "delete", "set_sharing", "group", "membership", "login"} {
			if strings.Contains(rule, never) {
				t.Errorf("AllowRules allows %s", rule)
			}
		}
	}
}

func TestAllowAndDeclineKeepOtherSettings(t *testing.T) {
	_, claude := env(t)
	settingsPath := filepath.Join(claude, "settings.json")
	put(t, settingsPath, `{
  "permissions": {"allow": ["Bash(ls)", "mcp__shmem__ask_memory"], "deny": ["Read(.env)"], "defaultMode": "auto"},
  "theme": "dark"
}`)
	if got := MemoryToolsStatus(); got != MemoryToolsUnasked {
		t.Fatalf("status before = %v", got)
	}
	added, err := AllowMemoryTools()
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != len(AllowRules())-1 || slices.Contains(added, "mcp__shmem__ask_memory") {
		t.Fatalf("added = %v", added)
	}
	allow := allowOf(t, claude)
	for _, rule := range append(AllowRules(), "Bash(ls)") {
		if !slices.Contains(allow, rule) {
			t.Errorf("allow lacks %s: %v", rule, allow)
		}
	}
	if got := MemoryToolsStatus(); got != MemoryToolsAllowed {
		t.Fatalf("status after yes = %v", got)
	}
	// Idempotent.
	if added, err := AllowMemoryTools(); err != nil || added != nil {
		t.Fatalf("second yes added %v, %v", added, err)
	}

	removed, err := DeclineMemoryTools()
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != len(AllowRules())-1 {
		t.Fatalf("removed = %v", removed)
	}
	// The rule the user wrote stays.
	if got := allowOf(t, claude); !reflect.DeepEqual(got, []string{"Bash(ls)", "mcp__shmem__ask_memory"}) {
		t.Fatalf("allow after no = %v", got)
	}
	text := readFile(t, settingsPath)
	for _, want := range []string{`"theme": "dark"`, `"Read(.env)"`, `"defaultMode": "auto"`} {
		if !strings.Contains(text, want) {
			t.Errorf("settings lost %s:\n%s", want, text)
		}
	}
	if got := MemoryToolsStatus(); got != MemoryToolsDeclined {
		t.Fatalf("status after no = %v", got)
	}
	// A no is kept: a sync adds nothing.
	if added, _ := SyncMemoryTools(); added != nil {
		t.Fatalf("sync after no added %v", added)
	}
}

func TestSyncRespectsUserRemoval(t *testing.T) {
	_, claude := env(t)
	if _, err := AllowMemoryTools(); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(claude, "settings.json"), `{"permissions": {"allow": ["mcp__shmem__ask_memory"]}}`)
	if added, err := SyncMemoryTools(); err != nil || added != nil {
		t.Fatalf("sync re-added removed rules: %v, %v", added, err)
	}
	// An explicit yes puts them back.
	if added, err := AllowMemoryTools(); err != nil || len(added) != len(AllowRules())-1 {
		t.Fatalf("explicit yes added %v, %v", added, err)
	}
}

func TestBroadUserRuleCountsAsAllowed(t *testing.T) {
	_, claude := env(t)
	put(t, filepath.Join(claude, "settings.json"), `{"permissions": {"allow": ["mcp__shmem", "Bash(shmem:*)"]}}`)
	if got := MemoryToolsStatus(); got != MemoryToolsAllowed {
		t.Fatalf("status = %v", got)
	}
	if added, err := AllowMemoryTools(); err != nil || added != nil {
		t.Fatalf("yes over a broad rule added %v, %v", added, err)
	}
}

func TestAllowRefusesUnparseableSettings(t *testing.T) {
	_, claude := env(t)
	put(t, filepath.Join(claude, "settings.json"), `{not json`)
	if _, err := AllowMemoryTools(); err == nil {
		t.Fatal("wrote over an unparseable settings.json")
	}
	if got := readFile(t, filepath.Join(claude, "settings.json")); got != `{not json` {
		t.Fatalf("settings changed: %s", got)
	}
}

// A rule the user already had at the yes, then removed, stays removed.
func TestSyncRespectsRemovalOfUserRule(t *testing.T) {
	_, claude := env(t)
	path := filepath.Join(claude, "settings.json")
	put(t, path, `{"permissions": {"allow": ["mcp__shmem", "Bash(shmem:*)"]}}`)
	if _, err := AllowMemoryTools(); err != nil {
		t.Fatal(err)
	}
	put(t, path, `{"permissions": {"allow": ["Bash(shmem:*)"]}}`)
	if added, err := SyncMemoryTools(); err != nil || added != nil {
		t.Fatalf("sync re-added a removed user rule: %v, %v", added, err)
	}
}

// A sync after a yes still adds a rule a newer release introduced.
func TestSyncAddsNewRule(t *testing.T) {
	_, claude := env(t)
	if _, err := AllowMemoryTools(); err != nil {
		t.Fatal(err)
	}
	prev := allowedMCPTools
	allowedMCPTools = append(slices.Clone(prev), "new_read_tool")
	t.Cleanup(func() { allowedMCPTools = prev })
	added, err := SyncMemoryTools()
	if err != nil || !reflect.DeepEqual(added, []string{"mcp__shmem__new_read_tool"}) {
		t.Fatalf("added = %v, %v", added, err)
	}
	if !slices.Contains(allowOf(t, claude), "mcp__shmem__new_read_tool") {
		t.Fatal("new rule not written")
	}
}
