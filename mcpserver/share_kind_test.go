package mcpserver

import (
	"encoding/json"
	"testing"

	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// A nomination reads the same wherever it is listed: the server's own
// lists (Item.Kind) and a client's, from the update share_updates sends.
func TestNominationKindMatchesAcrossTheWire(t *testing.T) {
	for _, it := range []staging.Item{
		{ID: "n-raw", SourceIDs: []string{"a", "b"}},
		{ID: "n-red", SourceIDs: []string{"a", "b"}, Form: staging.FormRedact, ShipIDs: []string{"x", "b"}},
		{ID: "n-nar", SourceIDs: []string{"a", "b", "c"}, Form: staging.FormNarrate, ShipIDs: []string{"x", "y"}},
		{ID: "n-old", SourceIDs: []string{"a"}, DistilledID: "d"},
	} {
		raw, _ := json.Marshal(shareUpdatesOf([]staging.Item{it})[0])
		var u shareclient.Update
		if err := json.Unmarshal(raw, &u); err != nil {
			t.Fatal(err)
		}
		if u.Kind() != it.Kind() {
			t.Errorf("%s: client reads %q, server %q", it.ID, u.Kind(), it.Kind())
		}
	}
	if got := (staging.Item{SourceIDs: []string{"a", "b", "c"}, Form: staging.FormNarrate, ShipIDs: []string{"x", "y"}}).Kind(); got != "narrated from 3 fact(s) as 2 facts" {
		t.Errorf("narration reads %q", got)
	}
}
