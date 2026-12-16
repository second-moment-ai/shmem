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
	// A read stored before capture labelled them: known by its content.
	if err := s.Add(types.Fact{ID: "u", Content: "[Bash] shmem ask why\nbecause", Source: types.SourceTool,
		Timestamp: sessionBase.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMembership("u", "team", "alice", time.Time{}); err != nil {
		t.Fatal(err)
	}
	all, _ := s.MembershipCount("team")
	shared, err := s.SharedMembershipCount("team")
	if err != nil || all != 3 || shared != 1 {
		t.Errorf("counts = %d all, %d shared (%v); want 3 and 1", all, shared, err)
	}
	// Cached until the memberships change: a new one is counted.
	if err := s.Add(types.Fact{ID: "n", Content: "n", Source: types.SourceUser,
		Timestamp: sessionBase.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMembership("n", "team", "alice", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if shared, err := s.SharedMembershipCount("team"); err != nil || shared != 2 {
		t.Errorf("after a new membership: shared = %d (%v), want 2", shared, err)
	}
	reads, err := s.ReadFactIDs([]types.FactID{"r", "m", "u"})
	if err != nil || len(reads) != 2 || !reads["r"] || !reads["u"] {
		t.Errorf("ReadFactIDs = %v (%v), want r and u", reads, err)
	}
}
