package cli

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Gemini settings.json uses the same nested matcher-group shape as Claude
// Code's settings.json. The merger must satisfy the same regression
// suite: preserve unrelated keys, preserve unrelated events, append-not-
// replace within shmem's events, and dedup shmem entries on re-init.

func TestMergeGeminiHooks_PreservesUnrelatedTopLevelKeys(t *testing.T) {
	existing := map[string]any{
		"mcpServers": map[string]any{
			"some-other-server": map[string]any{"command": "/usr/local/bin/foo"},
		},
		"theme": "dark",
	}

	got := mergeGeminiHooksIntoSettings(existing, "shmem", "gemini-cli")

	if got["mcpServers"] == nil || got["theme"] == nil {
		t.Fatalf("merge dropped unrelated top-level keys: %+v", got)
	}
	if got["theme"] != "dark" {
		t.Errorf("theme mutated: %+v", got["theme"])
	}
}

func TestMergeGeminiHooks_PreservesUnrelatedHookEvents(t *testing.T) {
	beforeTool := []any{
		map[string]any{
			"matcher": "write_.*",
			"hooks": []any{
				map[string]any{"type": "command", "command": "policy-check"},
			},
		},
	}
	existing := map[string]any{
		"hooks": map[string]any{
			"BeforeTool": beforeTool,
		},
	}

	got := mergeGeminiHooksIntoSettings(existing, "shmem", "gemini-cli")
	hooks := got["hooks"].(map[string]any)

	if !reflect.DeepEqual(hooks["BeforeTool"], beforeTool) {
		t.Errorf("BeforeTool was mutated:\nwant %+v\n got %+v", beforeTool, hooks["BeforeTool"])
	}
}

func TestMergeGeminiHooks_AppendsToExistingEvent(t *testing.T) {
	userHook := map[string]any{
		"hooks": []any{
			map[string]any{"type": "command", "command": "my-tool capture"},
		},
	}
	existing := map[string]any{
		"hooks": map[string]any{
			"BeforeAgent": []any{userHook},
		},
	}

	got := mergeGeminiHooksIntoSettings(existing, "shmem", "gemini-cli")
	groups := got["hooks"].(map[string]any)["BeforeAgent"].([]any)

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

func TestMergeGeminiHooks_ReinitDeduplicatesShmemEntries(t *testing.T) {
	settings := map[string]any{}
	settings = mergeGeminiHooksIntoSettings(settings, "shmem", "gemini-cli")
	settings = mergeGeminiHooksIntoSettings(settings, "shmem", "gemini-cli")
	settings = mergeGeminiHooksIntoSettings(settings, "shmem", "gemini-cli")

	hooks := settings["hooks"].(map[string]any)
	for _, event := range []string{"BeforeAgent", "AfterAgent"} {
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

// Both events shmem owns must end up wired to the right hook subcommand.
func TestMergeGeminiHooks_WiresExpectedSubcommands(t *testing.T) {
	settings := mergeGeminiHooksIntoSettings(nil, "shmem", "gemini-cli")
	hooks := settings["hooks"].(map[string]any)

	want := map[string]string{
		"BeforeAgent": "shmem hook user-message",
		"AfterAgent":  "shmem hook gemini-response",
	}
	for event, prefix := range want {
		groups, _ := hooks[event].([]any)
		if len(groups) != 1 {
			t.Fatalf("event %s: expected 1 matcher group, got %d", event, len(groups))
		}
		cmds := commandsIn(groups[0])
		if len(cmds) != 1 || !strings.HasPrefix(cmds[0], prefix) {
			t.Errorf("event %s: command %q does not start with %q", event, cmds, prefix)
		}
	}
}

// Coexistence with a non-shmem hook on one of shmem's events: the user's
// hook stays, shmem's previous entry is replaced on re-init, and the
// final command set is exactly the union we expect.
func TestMergeGeminiHooks_StripsOnlyShmemEntries(t *testing.T) {
	mixedGroup := map[string]any{
		"hooks": []any{
			map[string]any{"type": "command", "command": "shmem hook user-message"},
			map[string]any{"type": "command", "command": "my-tool capture"},
		},
	}
	existing := map[string]any{
		"hooks": map[string]any{
			"BeforeAgent": []any{mixedGroup},
		},
	}

	got := mergeGeminiHooksIntoSettings(existing, "shmem", "gemini-cli")
	groups := got["hooks"].(map[string]any)["BeforeAgent"].([]any)

	if len(groups) != 2 {
		t.Fatalf("expected 2 groups, got %d: %+v", len(groups), groups)
	}
	cmds0 := commandsIn(groups[0])
	if len(cmds0) != 1 || cmds0[0] != "my-tool capture" {
		t.Errorf("first group should contain only my-tool, got: %+v", cmds0)
	}

	allCmds := []string{}
	for _, g := range groups {
		allCmds = append(allCmds, commandsIn(g)...)
	}
	sort.Strings(allCmds)
	want := []string{"my-tool capture", "shmem hook user-message --caller-agent gemini-cli"}
	sort.Strings(want)
	if !reflect.DeepEqual(allCmds, want) {
		t.Errorf("commands after merge mismatch:\nwant %+v\n got %+v", want, allCmds)
	}
}
