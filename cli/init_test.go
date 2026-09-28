package cli

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestMergeHooks_PreservesUnrelatedTopLevelKeys ensures we don't clobber
// other keys (permissions, env, mcpServers, etc.) the user has put in
// settings.json.
func TestMergeHooks_PreservesUnrelatedTopLevelKeys(t *testing.T) {
	existing := map[string]any{
		"permissions": map[string]any{"allow": []any{"Bash(git:*)"}},
		"env":         map[string]any{"FOO": "bar"},
	}

	got := mergeHooksIntoSettings(existing, "shmem", "claude-code")

	if got["permissions"] == nil || got["env"] == nil {
		t.Fatalf("merge dropped unrelated top-level keys: %+v", got)
	}
	if !reflect.DeepEqual(got["env"], map[string]any{"FOO": "bar"}) {
		t.Errorf("env mutated: %+v", got["env"])
	}
}

// TestMergeHooks_PreservesUnrelatedHookEvents — events shmem doesn't own
// (PreToolUse, SessionStart, etc.) must survive a merge untouched.
func TestMergeHooks_PreservesUnrelatedHookEvents(t *testing.T) {
	preToolUse := []any{
		map[string]any{
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": "echo before",
				},
			},
		},
	}
	existing := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": preToolUse,
		},
	}

	got := mergeHooksIntoSettings(existing, "shmem", "claude-code")
	hooks := got["hooks"].(map[string]any)

	if !reflect.DeepEqual(hooks["PreToolUse"], preToolUse) {
		t.Errorf("PreToolUse was mutated:\nwant %+v\n got %+v", preToolUse, hooks["PreToolUse"])
	}
}

// TestMergeHooks_AppendsToExistingEvent — when a user already has hooks on
// an event shmem owns (e.g. their own UserPromptSubmit handler), shmem's
// hook must be appended, not replace it.
func TestMergeHooks_AppendsToExistingEvent(t *testing.T) {
	userHook := map[string]any{
		"hooks": []any{
			map[string]any{
				"type":    "command",
				"command": "my-tool capture",
			},
		},
	}
	existing := map[string]any{
		"hooks": map[string]any{
			"UserPromptSubmit": []any{userHook},
		},
	}

	got := mergeHooksIntoSettings(existing, "shmem", "claude-code")
	groups := got["hooks"].(map[string]any)["UserPromptSubmit"].([]any)

	if len(groups) != 2 {
		t.Fatalf("expected 2 groups (user + shmem), got %d: %+v", len(groups), groups)
	}
	if !reflect.DeepEqual(groups[0], userHook) {
		t.Errorf("user hook was modified:\nwant %+v\n got %+v", userHook, groups[0])
	}
	cmds := commandsIn(groups[1])
	if len(cmds) != 1 || !strings.HasPrefix(cmds[0], "shmem hook user-message") {
		t.Errorf("appended group is not shmem's hook: %+v", groups[1])
	}
}

// TestMergeHooks_ReinitDeduplicatesShmemEntries — running init multiple
// times must not accumulate shmem's own hook entries.
func TestMergeHooks_ReinitDeduplicatesShmemEntries(t *testing.T) {
	settings := map[string]any{}
	settings = mergeHooksIntoSettings(settings, "shmem", "claude-code")
	settings = mergeHooksIntoSettings(settings, "shmem", "claude-code")
	settings = mergeHooksIntoSettings(settings, "shmem", "claude-code")

	hooks := settings["hooks"].(map[string]any)
	for _, event := range []string{"UserPromptSubmit", "PostToolUse", "Stop"} {
		groups := hooks[event].([]any)
		var shmemCount int
		for _, g := range groups {
			for _, c := range commandsIn(g) {
				if strings.HasPrefix(c, "shmem hook ") {
					shmemCount++
				}
			}
		}
		if shmemCount != 1 {
			t.Errorf("event %s has %d shmem entries after 3 inits, want 1", event, shmemCount)
		}
	}
}

// TestMergeHooks_StripsOnlyShmemEntries — when refreshing, we must strip
// shmem's own previous entries but leave coexisting non-shmem hooks alone.
func TestMergeHooks_StripsOnlyShmemEntries(t *testing.T) {
	mixedGroup := map[string]any{
		"hooks": []any{
			map[string]any{"type": "command", "command": "shmem hook user-message"},
			map[string]any{"type": "command", "command": "my-tool capture"},
		},
	}
	existing := map[string]any{
		"hooks": map[string]any{
			"UserPromptSubmit": []any{mixedGroup},
		},
	}

	got := mergeHooksIntoSettings(existing, "shmem", "claude-code")
	groups := got["hooks"].(map[string]any)["UserPromptSubmit"].([]any)

	// The first group should now contain only my-tool (shmem stripped).
	// The second group is shmem's freshly-appended entry.
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups, got %d: %+v", len(groups), groups)
	}
	cmds0 := commandsIn(groups[0])
	if len(cmds0) != 1 || cmds0[0] != "my-tool capture" {
		t.Errorf("first group should contain only my-tool, got: %+v", cmds0)
	}
	cmds1 := commandsIn(groups[1])
	if len(cmds1) != 1 || !strings.HasPrefix(cmds1[0], "shmem hook user-message") {
		t.Errorf("second group should be shmem's, got: %+v", cmds1)
	}
}

// TestMergeHooks_ShmemCmdWithSpacesInPath — ensures the prefix-strip uses
// the full command as a prefix and isn't fooled by a sub-string match.
func TestMergeHooks_ShmemCmdWithSpacesInPath(t *testing.T) {
	// Absolute-path install (e.g. when shmem is not on PATH).
	abs := "/Users/me/.shmem/bin/shmem"

	// First init writes shmem entries with the absolute path.
	settings := mergeHooksIntoSettings(nil, abs, "claude-code")

	// User adds their own hook that mentions "shmem" but isn't ours.
	uph := settings["hooks"].(map[string]any)["UserPromptSubmit"].([]any)
	uph = append(uph, map[string]any{
		"hooks": []any{
			map[string]any{"type": "command", "command": "echo shmem ran"},
		},
	})
	settings["hooks"].(map[string]any)["UserPromptSubmit"] = uph

	// Re-init.
	settings = mergeHooksIntoSettings(settings, abs, "claude-code")

	// The "echo shmem ran" hook must survive.
	groups := settings["hooks"].(map[string]any)["UserPromptSubmit"].([]any)
	allCmds := []string{}
	for _, g := range groups {
		allCmds = append(allCmds, commandsIn(g)...)
	}
	sort.Strings(allCmds)
	want := []string{abs + " hook user-message --caller-agent claude-code", "echo shmem ran"}
	sort.Strings(want)
	if !reflect.DeepEqual(allCmds, want) {
		t.Errorf("commands after re-init mismatch:\nwant %+v\n got %+v", want, allCmds)
	}
}

// commandsIn extracts the `command` field from each inner hook in a matcher
// group. Helper for assertions.
func commandsIn(group any) []string {
	gm, ok := group.(map[string]any)
	if !ok {
		return nil
	}
	innerHooks, _ := gm["hooks"].([]any)
	out := make([]string, 0, len(innerHooks))
	for _, h := range innerHooks {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if cmd, ok := hm["command"].(string); ok {
			out = append(out, cmd)
		}
	}
	return out
}
