package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A reader in another account is told a project's size without its reads.
func TestSharedMembershipCount_LeavesOutReads(t *testing.T) {
	s := newTestStore(t)
	for i, id := range []string{"r", "m"} {
		meta := map[string]string{}
		if id == "r" {
			meta = readfact.Label(meta)
		}
		if err := s.Add(types.Fact{ID: types.FactID(id), Content: id, Source: types.SourceUser,
			Timestamp: sessionBase.Add(time.Duration(i) * time.Minute), Metadata: meta}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddMembership(types.FactID(id), "team", "alice", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := s.MembershipCount("team")
	shared, err := s.SharedMembershipCount("team")
	if err != nil || all != 2 || shared != 1 {
		t.Errorf("counts = %d all, %d shared (%v); want 2 and 1", all, shared, err)
	}
}
