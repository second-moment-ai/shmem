package sharing_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A replica shared into the sharer's own project, spelled with their
// owner prefix, goes over the wire and must still arrive as a replica:
// the metadata allowlist drops the local marker the transport reads to
// claim one, so the share keeps it until the transport has.
func TestReshareOwnPrefixedKeepsReplicaClaim(t *testing.T) {
	w := newE2EWorld(t, "rw")
	w.alice.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := types.NewFactID()
	if _, err := memDB.InsertFact(types.Fact{ID: id, Content: "bob's note alice swept in",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "bob", OwnerUser: "bob",
		Metadata: map[string]string{store.ViaKey: store.ViaSweep, "session_id": "bob-s"}}); err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()
	if _, err := w.alice.publisher(t).Share([]string{string(id)}, "alice/team"); err != nil {
		t.Fatalf("share: %v", err)
	}

	server, err := db.Open(filepath.Join(w.aliceServerRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	got, err := server.Store.Get(id)
	if err != nil || got == nil {
		t.Fatalf("alice's server root should hold the replica: %v", err)
	}
	if got.Metadata[store.ViaKey] == "" {
		t.Errorf("the replica landed as alice's own bytes: %v", got.Metadata)
	}
	if got.Metadata["session_id"] != "" {
		t.Errorf("bob's session id travelled: %v", got.Metadata)
	}
}
