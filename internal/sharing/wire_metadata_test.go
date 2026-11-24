package sharing

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/store"
)

// The share transports read the replica marker to claim a re-shared
// replica as one, so it survives the allowlist until they drop it.
func TestWireFactMetadataKeepsReplicaMarker(t *testing.T) {
	got := wireFactMetadata(map[string]string{store.ViaKey: store.ViaSweep, "session_id": "s", "url": "https://example.com/1"})
	if got[store.ViaKey] != store.ViaSweep || got["url"] == "" || got["session_id"] != "" {
		t.Errorf("wireFactMetadata = %v", got)
	}
	if wireFactMetadata(map[string]string{"session_id": "s"}) != nil {
		t.Error("nothing that travels should be nil")
	}
}
