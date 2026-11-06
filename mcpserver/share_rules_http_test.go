package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
)

func TestShareRulesOverHTTP(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	ctx := context.Background()

	var doc staging.RulesDoc
	if err := json.Unmarshal([]byte(call(t, alice, "get_share_rules", nil)), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "" || doc.Customized {
		t.Fatalf("fresh account rules = %+v; want no file yet", doc)
	}

	rules := "rules:\n  - title: decisions\n    criteria: design decisions and why\n"
	var res struct {
		Applied bool   `json:"applied"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(call(t, alice, "set_share_rules", map[string]any{"content": rules})), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Applied || res.Version == "" {
		t.Fatalf("set_share_rules = %+v", res)
	}
	cfg, err := staging.LoadRulesConfig(aliceRoot)
	if err != nil || len(cfg.Rules) != 1 || cfg.Rules[0].Title != "decisions" {
		t.Fatalf("rules in alice's root = %+v, %v", cfg, err)
	}

	// A write based on a stale version is refused.
	if _, err := alice.CallTool(ctx, "set_share_rules", map[string]any{"content": "rules: []\n", "version": "stale"}); err == nil ||
		!strings.Contains(err.Error(), "changed since you read them") {
		t.Fatalf("stale write: err = %v", err)
	}
	// Invalid YAML is refused.
	if _, err := alice.CallTool(ctx, "set_share_rules", map[string]any{"content": "rules: [", "version": res.Version}); err == nil {
		t.Fatal("unparseable rules should be refused")
	}
	// A move from another machine doesn't overwrite rules already set.
	if err := json.Unmarshal([]byte(call(t, alice, "set_share_rules", map[string]any{
		"content": "rules:\n  - title: other\n    criteria: x\n", "if_default": true,
	})), &res); err != nil {
		t.Fatal(err)
	}
	if res.Applied {
		t.Fatal("if_default must not replace the user's own rules")
	}

	// Discards moved from another machine suppress the same span here.
	items := []staging.Item{{Title: "turned down", Rule: "decisions", SourceIDs: []string{"a", "b"}}}
	standing := []shares.Entry{{ID: "e1", Action: shares.ActionPublish, Unit: shares.UnitFact,
		Selector: "c", Target: "team", SourceIDs: []string{"c", "d"}}}
	args := map[string]any{"discards": items, "shares": standing}
	if out := call(t, alice, "import_share_history", args); !strings.Contains(out, "Imported 1 of 1 discarded nominations, 0 of 0 pending nominations and 1 of 1 standing shares") {
		t.Fatalf("import = %q", out)
	}
	if out := call(t, alice, "import_share_history", args); !strings.Contains(out, "Imported 0 of 1 discarded nominations, 0 of 0 pending nominations and 0 of 1") {
		t.Fatalf("re-import = %q; want idempotent", out)
	}
	ledger, err := shares.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if active, _ := ledger.ActiveShares(); len(active) != 1 || len(active[0].SourceIDs) != 2 {
		t.Fatalf("alice's ledger = %+v; want the imported span", active)
	}
}
