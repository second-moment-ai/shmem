package sharing

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A fact shared into another user's root leaves its provenance stamps
// behind: they describe the owner's machine and checkout, not the fact.
func TestWireMetadataStripsStamps(t *testing.T) {
	got := wireMetadata(map[string]string{
		types.StampRepo:          "github.com/acme/billing",
		types.StampBranch:        "main",
		types.StampDir:           "~/src/billing",
		types.StampHost:          "laptop",
		types.StampCloud:         "codespaces",
		types.StampProjectSource: "marker",
		types.StampAppProject:    "Q3 planning",
		"session_id":             "sess-1",
		"kind":                   "note",
		"distilled_from":         "a,b",
	})
	for k, v := range got {
		if types.IsStampKey(k) {
			t.Errorf("shared copy carries %s=%q", k, v)
		}
	}
	if got["kind"] != "note" {
		t.Errorf("audience metadata should still travel: %v", got)
	}
	if got := wireMetadata(map[string]string{types.StampHost: "laptop"}); len(got) != 0 {
		t.Errorf("stamps-only metadata should travel as nothing, got %v", got)
	}
}
