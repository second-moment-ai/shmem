package mcpserver

import (
	"context"
	"strings"
	"testing"
)

// The default project is the absence of a membership, so share_facts
// refuses it as a target, by any spelling, with a message that says why,
// rather than failing at the membership write.
func TestShareFactsRefusesDefaultTargetOverHTTP(t *testing.T) {
	alice, _, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	fact := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the deploy runs from the release tag"}))

	for _, to := range []string{"default", "alice/default"} {
		_, err := alice.CallTool(context.Background(), "share_facts", map[string]any{"fact_ids": []string{fact}, "to": to})
		if err == nil {
			t.Fatalf("share to %q: want a refusal", to)
		}
		if !strings.Contains(err.Error(), "no project to share them into") {
			t.Errorf("share to %q: want the default-target refusal, got: %v", to, err)
		}
	}
}
