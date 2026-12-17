package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// share_show tells a fact's owner what it was made from, and names the
// teammate for a fact someone else wrote into their project — never
// that teammate's provenance.
func TestShareShowDerivation(t *testing.T) {
	alice, bob, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "rw"})

	src := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the runner storm capped retries at 3"}))
	gone := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "a source deleted after the share"}))
	// Facts carrying shmem's reserved keys arrive as sync brings them,
	// through replicate_memory; add_memory refuses those keys.
	distilled := factIDIn(t, call(t, alice, "replicate_memory", map[string]any{
		"content":  "# Retry cap\n\nCapped at 3 after the runner storm.",
		"metadata": map[string]string{"distilled_from": src + "," + gone},
	}))
	call(t, alice, "delete_memory", map[string]any{"fact_ids": []string{gone}})
	plain := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "a note shared as written"}))
	bobs := factIDIn(t, call(t, bob, "replicate_memory", map[string]any{
		"content": "bob's note in alice's project", "project": "alice/team",
		"metadata": map[string]string{"distilled_from": "bob-private-1"},
	}))

	show := func(id string) map[string]any {
		var out map[string]any
		if err := json.Unmarshal([]byte(call(t, alice, "share_show", map[string]any{"fact_id": id})), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := show(distilled)
	d, _ := got["derived"].(map[string]any)
	if d["kind"] != "distilled" || len(d["source_ids"].([]any)) != 2 || d["source_ids"].([]any)[0] != src {
		t.Errorf("distilled fact: derived = %v", got["derived"])
	}
	if del, _ := d["deleted"].([]any); len(del) != 1 || del[0] != gone {
		t.Errorf("distilled fact: deleted = %v, want [%s]", d["deleted"], gone)
	}
	if got := show(plain); got["derived"] != nil || got["shared_by"] != nil {
		t.Errorf("plain fact: %v / %v", got["derived"], got["shared_by"])
	}
	got = show(bobs)
	if got["shared_by"] != "bob" || got["derived"] != nil {
		t.Errorf("bob's fact: shared_by = %v, derived = %v", got["shared_by"], got["derived"])
	}
}

// A teammate can show a fact shared to them: it lives in the sharer's
// root, so share_show finds it through the caller's grants and names
// who shared it, never how it was made. A fact not shared stays out of
// reach.
func TestShareShowFactSharedToCaller(t *testing.T) {
	alice, bob, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})

	src := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "a private source"}))
	shared := factIDIn(t, call(t, alice, "replicate_memory", map[string]any{
		"content":  "# Retry cap\n\nCapped at 3.",
		"metadata": map[string]string{"distilled_from": src},
	}))
	call(t, alice, "share_facts", map[string]any{"fact_ids": []string{shared}, "to": "team"})

	var out map[string]any
	if err := json.Unmarshal([]byte(call(t, bob, "share_show", map[string]any{"fact_id": shared})), &out); err != nil {
		t.Fatal(err)
	}
	if out["shared_by"] != "alice" || out["derived"] != nil || !strings.Contains(fmt.Sprint(out["content"]), "Capped at 3.") {
		t.Errorf("bob's view of alice's share = %v", out)
	}
	// The space is all bob's view knows of the placement: no zero-valued
	// actor or timestamp stands in for what it doesn't.
	pls, _ := out["placements"].([]any)
	if len(pls) != 1 {
		t.Fatalf("placements = %v, want one", out["placements"])
	}
	pl, _ := pls[0].(map[string]any)
	if pl["project"] == "" || pl["project"] == nil {
		t.Errorf("placement lacks its space: %v", pl)
	}
	for _, k := range []string{"actor", "ts"} {
		if v, ok := pl[k]; ok {
			t.Errorf("placement carries an empty %s: %v", k, v)
		}
	}
	if _, err := bob.CallTool(context.Background(), "share_show", map[string]any{"fact_id": src}); err == nil {
		t.Error("bob could show a fact alice never shared")
	}
}
