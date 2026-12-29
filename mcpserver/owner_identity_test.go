package mcpserver

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A pushed fact's owner_user must name the pusher's account. It is the
// canonical identity every authorization decision reads, so letting a
// grantee claim someone else's would hand them that person's voice.
func TestAddMembershipRejectsOwnerSpoof(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	l := newTestLLM()

	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	_, err := AddMembershipSrv(l, writer, string(types.NewFactID()), "team-memories", &MembershipFactPayload{
		Content:    "not taylor's to claim",
		Source:     "user",
		CallerUser: "taylor",
		OwnerUser:  "dan",
	})
	if err == nil {
		t.Fatalf("owner spoof as %q must be refused, got <nil>", "dan")
	}
	if !strings.Contains(err.Error(), "owned by you") {
		t.Errorf("error should name the owner problem, got: %v", err)
	}
}

// An absent owner_user is normalized to the authenticated pusher, so a
// client that predates the field still shares correctly.
func TestAddMembershipNormalizesAbsentOwner(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	l := newTestLLM()

	owner := RequestScope{Owner: "dan"}
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	id := types.NewFactID()
	if _, err := AddMembershipSrv(l, writer, string(id), "team-memories", &MembershipFactPayload{
		Content: "taylor's note", Source: "user", CallerUser: "taylor",
	}); err != nil {
		t.Fatalf("wire share: %v", err)
	}

	got, err := GetFactsSrv(l, owner, []string{string(id)})
	if err != nil {
		t.Fatalf("get facts: %v", err)
	}
	if len(got.Facts) != 1 {
		t.Fatalf("expected the pushed fact, got %d", len(got.Facts))
	}
	if got.Facts[0].OwnerUser != "taylor" {
		t.Errorf("owner_user should be stamped from the token, got %q", got.Facts[0].OwnerUser)
	}
}

// The owner is taken from the token, never from the single-player
// "writer is owner" fallback in insertArgs — that fallback would stamp a
// device-qualified author stamp as the canonical owner on the server.
func TestAddMembershipOwnerComesFromToken(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	l := newTestLLM()

	owner := RequestScope{Owner: "dan"}
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	id := types.NewFactID()
	if _, err := AddMembershipSrv(l, writer, string(id), "team-memories", &MembershipFactPayload{
		Content:    "taylor's note from a laptop",
		Source:     "user",
		CallerUser: "taylor",
		OwnerUser:  "taylor",
	}); err != nil {
		t.Fatalf("wire share: %v", err)
	}

	got, err := GetFactsSrv(l, owner, []string{string(id)})
	if err != nil {
		t.Fatalf("get facts: %v", err)
	}
	if len(got.Facts) != 1 {
		t.Fatalf("expected the pushed fact, got %d", len(got.Facts))
	}
	if got.Facts[0].OwnerUser != "taylor" {
		t.Errorf("owner_user = %q, want %q", got.Facts[0].OwnerUser, "taylor")
	}
	if got.Facts[0].CallerUser != "taylor" {
		t.Errorf("caller_user should be preserved verbatim, got %q", got.Facts[0].CallerUser)
	}
}
