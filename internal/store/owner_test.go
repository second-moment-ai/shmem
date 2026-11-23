package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestOwnerCountsAndRenameOwner(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	// Locally owner_user defaults to caller_user ("writer is owner"),
	// which is how a device-qualified stamp ends up as the canonical
	// owner and blocks sharing.
	for _, caller := range []string{"sparks@sandcircle", "sparks@sandcircle", "sparks@otherbox"} {
		if err := s.Add(types.Fact{
			ID:         types.NewFactID(),
			Content:    "note from " + caller,
			Source:     types.SourceUser,
			Timestamp:  time.Now(),
			CallerUser: caller,
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	counts, _, err := s.OwnerCounts()
	if err != nil {
		t.Fatalf("owner counts: %v", err)
	}
	if counts["sparks@sandcircle"] != 2 || counts["sparks@otherbox"] != 1 {
		t.Fatalf("unexpected owner counts: %+v", counts)
	}

	// The backfill repoints owner_user only.
	n, _, err := s.RenameOwner("sparks@sandcircle", "sparks")
	if err != nil {
		t.Fatalf("rename owner: %v", err)
	}
	if n != 2 {
		t.Errorf("renamed %d facts, want 2", n)
	}

	counts, _, err = s.OwnerCounts()
	if err != nil {
		t.Fatalf("owner counts: %v", err)
	}
	if counts["sparks"] != 2 {
		t.Errorf("owner sparks = %d, want 2", counts["sparks"])
	}
	if _, still := counts["sparks@sandcircle"]; still {
		t.Errorf("old owner should be gone: %+v", counts)
	}
	if counts["sparks@otherbox"] != 1 {
		t.Errorf("untargeted owner should be untouched: %+v", counts)
	}

	// Authorship — including which machine wrote it — survives.
	facts, err := s.All()
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	stamps := map[string]int{}
	for _, f := range facts {
		stamps[f.CallerUser]++
	}
	if stamps["sparks@sandcircle"] != 2 {
		t.Errorf("caller_user must not be rewritten, got %+v", stamps)
	}
}

// The unified DB holds teammates' facts too, swept or pulled from
// shared projects with their real account in owner_user. An ownership
// backfill must leave those alone: claiming them would mix another
// person's content into --mine and destroy the distinction owner_user
// exists to draw.
func TestRenameOwnerSkipsReplicas(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	mine := types.NewFactID()
	if err := s.Add(types.Fact{
		ID: mine, Content: "my note", Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "sparks@sandcircle",
	}); err != nil {
		t.Fatalf("add own: %v", err)
	}
	// A teammate's fact, arrived by sweep: their owner, replica marker.
	theirs := types.NewFactID()
	if err := s.Add(types.Fact{
		ID: theirs, Content: "alice's note", Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "alice", OwnerUser: "alice",
		Metadata: map[string]string{ViaKey: ViaSweep},
	}); err != nil {
		t.Fatalf("add replica: %v", err)
	}

	local, replica, err := s.OwnerCounts()
	if err != nil {
		t.Fatalf("owner counts: %v", err)
	}
	if local["sparks@sandcircle"] != 1 {
		t.Errorf("local owners = %+v, want one sparks@sandcircle", local)
	}
	if replica["alice"] != 1 {
		t.Errorf("replica owners = %+v, want one alice", replica)
	}
	if _, leaked := local["alice"]; leaked {
		t.Errorf("a replica must not count as locally authored: %+v", local)
	}

	// Even named explicitly, a replica's owner is not rewritten.
	if n, _, err := s.RenameOwner("alice", "sparks"); err != nil {
		t.Fatalf("rename owner: %v", err)
	} else if n != 0 {
		t.Errorf("rewrote %d replica row(s); must be 0", n)
	}

	got, err := s.Get(theirs)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.OwnerUser != "alice" {
		t.Errorf("replica owner = %q, want alice", got.OwnerUser)
	}
}

func TestRenameOwnerRejectsEmptyTarget(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	if _, _, err := s.RenameOwner("sparks@sandcircle", ""); err == nil {
		t.Error("an empty target would orphan ownership; must be refused")
	}
}

func TestRenameOwnerSameIdentityIsNoop(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	n, _, err := s.RenameOwner("sparks", "sparks")
	if err != nil {
		t.Fatalf("rename owner: %v", err)
	}
	if n != 0 {
		t.Errorf("no-op rename touched %d rows", n)
	}
}

// One row whose metadata isn't JSON must not block the backfill for
// every other row: the rename skips it and says so, and OwnerCounts
// reports it apart (MalformedOwners), never as another account's.
func TestRenameOwnerSkipsMalformedMetadata(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	var bad types.FactID
	for i, meta := range []map[string]string{nil, {"k": "v"}, nil} {
		id := types.NewFactID()
		if err := s.Add(types.Fact{
			ID: id, Content: "note", Source: types.SourceUser,
			Timestamp: time.Now(), CallerUser: "sparks@sandcircle", Metadata: meta,
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
		if i == 2 {
			bad = id
		}
	}
	if _, err := s.db.Exec(`UPDATE facts SET metadata = 'not json' WHERE id = ?`, string(bad)); err != nil {
		t.Fatalf("corrupt metadata: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE facts SET metadata = '' WHERE metadata IS NULL`); err != nil {
		t.Fatalf("blank metadata: %v", err)
	}

	n, skipped, err := s.RenameOwner("sparks@sandcircle", "sparks")
	if err != nil {
		t.Fatalf("rename owner: %v", err)
	}
	if n != 2 || skipped != 1 {
		t.Errorf("renamed %d, skipped %d; want 2 and 1", n, skipped)
	}
	got, err := s.Get(bad)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.OwnerUser != "sparks@sandcircle" {
		t.Errorf("malformed row's owner = %q, want it left alone", got.OwnerUser)
	}

	local, other, err := s.OwnerCounts()
	if err != nil {
		t.Fatalf("owner counts: %v", err)
	}
	if local["sparks"] != 2 || local["sparks@sandcircle"] != 0 || other["sparks@sandcircle"] != 0 {
		t.Errorf("owner counts local=%+v other=%+v; the malformed row is neither", local, other)
	}
	bad2, err := s.MalformedOwners()
	if err != nil {
		t.Fatalf("malformed owners: %v", err)
	}
	if bad2["sparks@sandcircle"] != 1 || len(bad2) != 1 {
		t.Errorf("malformed owners = %v, want the one row under its stamp", bad2)
	}
}
