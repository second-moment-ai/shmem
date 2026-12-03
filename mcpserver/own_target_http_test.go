package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// On the server, a target that names the caller's own account as owner
// is the caller's own project: rules aimed that way install without a
// warning, and a share to it lands in the bare-named project, where a
// second share of the same fact to the bare name finds it already there.
func TestOwnAccountAsTargetOwnerOverHTTP(t *testing.T) {
	alice, _, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})

	var res struct {
		Applied  bool     `json:"applied"`
		Version  string   `json:"version"`
		Warnings []string `json:"warnings"`
	}
	set := func(content string) {
		t.Helper()
		res.Warnings = nil
		out := call(t, alice, "set_share_rules", map[string]any{"content": content, "version": res.Version})
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal(err)
		}
	}
	set("settings:\n  default-target: alice/team\nrules:\n  - title: decisions\n    criteria: design decisions\n    target: alice/team\n")
	if !res.Applied || len(res.Warnings) != 0 {
		t.Fatalf("rules aimed at the caller's own account: %+v", res)
	}
	set("settings:\n  default-target: alice/team\nrules:\n  - title: decisions\n    criteria: design decisions\n    target: carol/team\n")
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `"carol/team"`) {
		t.Fatalf("a foreign owner the server doesn't know must still warn, alone: %+v", res)
	}

	fact := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the deploy runs from the release tag", "project": "notes"}))
	if out := call(t, alice, "share_facts", map[string]any{"fact_ids": []string{fact}, "to": "alice/team"}); !strings.Contains(out, "Shared 1 fact") {
		t.Fatalf("share to the own-qualified name: %s", out)
	}
	got := func() string {
		return call(t, alice, "recall_memory", map[string]any{"query": "deploy release tag", "project": "team"})
	}
	if !strings.Contains(got(), "release tag") {
		t.Errorf("the fact is not in the bare-named project:\n%s", got())
	}
	if log := call(t, alice, "share_log", map[string]any{"project": "alice/team"}); !strings.Contains(log, fact) {
		t.Errorf("share_log by the own-qualified name misses the share:\n%s", log)
	}
	if _, err := alice.CallTool(context.Background(), "share_facts", map[string]any{"fact_ids": []string{fact}, "to": "team"}); err == nil {
		t.Error("a second share of the same fact to the bare name must find it already shared")
	}
	if out := call(t, alice, "unshare_facts", map[string]any{"fact_id": fact, "from": "alice/team"}); strings.Contains(got(), "release tag") {
		t.Errorf("unshare by the own-qualified name left the fact in the project: %s", out)
	}
}
