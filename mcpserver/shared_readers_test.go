package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sharedTeam sets up alice's project "team", shared with bob through
// alice's group "crew" at perm, plus a private fact of alice's outside
// it. It returns the private fact's id.
func sharedTeam(t *testing.T, perm string) (alice, bob *remotedb.RemoteMemoryDB, privateID string) {
	t.Helper()
	a, b, _ := accountClients(t)
	call(t, a, "create_project", map[string]any{"name": "team"})
	call(t, a, "create_group", map[string]any{"name": "crew"})
	call(t, a, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, b, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, a, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": perm})
	privateID = factIDIn(t, call(t, a, "add_memory", map[string]any{
		"content": "alice private: the acquisition price is 42 million", "dedup_key": "known-key",
	}))
	return a, b, privateID
}

// A collaborator who read a fact can't put it back after the owner
// retracted it: where the owner's facts go is the owner's call.
func TestRetractedFactCannotBeReattached(t *testing.T) {
	alice, bob, _ := accountClients(t)
	ctx := context.Background()
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "rw"})
	content := "oops: the staging db password is hunter2"
	id := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": content}))
	call(t, alice, "share_facts", map[string]any{"fact_ids": []string{id}, "to": "team"})
	if !strings.Contains(call(t, bob, "recall_memory", map[string]any{"query": "staging password", "project": "alice/team"}), "hunter2") {
		t.Fatal("setup: bob should see the shared fact")
	}
	call(t, alice, "unshare_facts", map[string]any{"fact_id": id, "from": "team"})

	if _, err := bob.CallTool(ctx, "add_membership", map[string]any{
		"fact_id": id, "project": "alice/team", "fact": map[string]any{"content": content},
	}); err == nil {
		t.Fatal("re-attaching the owner's retracted fact should be refused")
	}
	if got := call(t, bob, "recall_memory", map[string]any{"query": "staging password", "project": "alice/team"}); strings.Contains(got, "hunter2") {
		t.Fatalf("retracted fact is back in alice/team:\n%s", got)
	}
}

// Statistics count the owner's whole store, so a reader of one project
// doesn't get them; and a remote caller never sees server paths.
func TestStatsNotForSharedReaders(t *testing.T) {
	alice, bob, _ := sharedTeam(t, "r")
	ctx := context.Background()
	for _, tool := range []string{"get_stats", "list_sources"} {
		if out, err := bob.CallTool(ctx, tool, map[string]any{"project": "alice/team"}); err == nil {
			t.Errorf("%s on alice/team should be refused, got:\n%s", tool, out)
		}
	}
	if out := call(t, alice, "get_stats", nil); strings.Contains(out, "Path:") {
		t.Errorf("get_stats over HTTP shows a server path:\n%s", out)
	}
}

// A writer into a shared project can't use dedup keys or fact ids to
// learn which of the owner's facts exist outside it.
func TestSharedWriterGetsNoExistenceOracle(t *testing.T) {
	alice, bob, privateID := sharedTeam(t, "rw")
	ctx := context.Background()

	out, err := bob.CallTool(ctx, "add_memory", map[string]any{
		"content": "bob's guess", "project": "alice/team", "dedup_key": "known-key",
	})
	if err != nil || strings.Contains(out, "already stored") {
		t.Fatalf("bob's write with the owner's dedup key: %q, %v; want a fresh insert", out, err)
	}
	if out, err := bob.CallTool(ctx, "add_memory", map[string]any{
		"content": "x", "project": "alice/team", "id": privateID,
	}); err == nil {
		t.Fatalf("writing under the owner's fact id should be refused, got %q", out)
	}
	// Bob's own retry still dedups against his own earlier write.
	out, err = bob.CallTool(ctx, "add_memory", map[string]any{
		"content": "bob's guess", "project": "alice/team", "dedup_key": "known-key",
	})
	if err != nil || !strings.Contains(out, "already stored") {
		t.Fatalf("bob's retry: %q, %v; want already stored", out, err)
	}
	if got := call(t, alice, "recall_memory", map[string]any{"query": "acquisition price"}); !strings.Contains(got, "42 million") {
		t.Fatalf("alice's private fact disturbed:\n%s", got)
	}

	// delete_memory treats a fact outside the grant like one that
	// doesn't exist: a no-op either way, and the owner's fact survives.
	outPrivate, errPrivate := bob.CallTool(ctx, "delete_memory", map[string]any{"fact_ids": []string{privateID}, "project": "alice/team"})
	outMissing, errMissing := bob.CallTool(ctx, "delete_memory", map[string]any{"fact_ids": []string{"00000000-0000-4000-8000-000000000000"}, "project": "alice/team"})
	if (errPrivate == nil) != (errMissing == nil) || outPrivate != outMissing {
		t.Errorf("delete answers differ:\n  exists elsewhere: %q %v\n  doesn't exist:    %q %v", outPrivate, errPrivate, outMissing, errMissing)
	}
	if got := call(t, alice, "recall_memory", map[string]any{"query": "acquisition price"}); !strings.Contains(got, "42 million") {
		t.Fatalf("bob's delete reached alice's private fact:\n%s", got)
	}
}

// Every refusal of another account's project reads the same, so no
// account can list which accounts and projects exist.
func TestCrossUserRefusalsAreUniform(t *testing.T) {
	alice, bob, _ := accountClients(t)
	ctx := context.Background()
	call(t, alice, "create_project", map[string]any{"name": "secret"})
	var msgs []string
	for _, ref := range []string{"nobody/team", "alice/missing", "alice/secret"} {
		_, err := bob.CallTool(ctx, "recall_memory", map[string]any{"query": "x", "project": ref})
		if err == nil {
			t.Fatalf("%s: want refusal", ref)
		}
		msgs = append(msgs, strings.ReplaceAll(err.Error(), ref, "REF"))
	}
	for _, m := range msgs[1:] {
		if m != msgs[0] {
			t.Errorf("refusals differ:\n  %s\n  %s", msgs[0], m)
		}
	}
}

// The default project holds everything captured outside a project: it
// can't be shared, and a grant on it isn't honored.
func TestDefaultProjectIsNeverShared(t *testing.T) {
	alice, bob, _ := accountClients(t)
	ctx := context.Background()
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "create_project", map[string]any{"name": "default"})
	for _, p := range []string{"", "default"} {
		if _, err := alice.CallTool(ctx, "share_project", map[string]any{"project": p, "group": "alice/crew", "permission": "r"}); err == nil ||
			!strings.Contains(err.Error(), "default project can't be shared") {
			t.Errorf("share_project %q: err = %v, want the default-project refusal", p, err)
		}
	}
	call(t, alice, "add_memory", map[string]any{"content": "alice's everyday capture about zebras"})
	if out, err := bob.CallTool(ctx, "recall_memory", map[string]any{"query": "zebras", "project": "alice/default"}); err == nil {
		t.Fatalf("alice/default should be refused, got:\n%s", out)
	}
}

// A grant left on the default project from before it was refused isn't
// listed as shared either, so readers' clients drop what they hold.
func TestLegacyDefaultGrantIsNotListed(t *testing.T) {
	alice, bob, aliceRoot := accountClients(t)
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	dir := filepath.Join(aliceRoot, "projects", "default")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := permissions.SaveProjectPermissions(dir, &permissions.ProjectPermissions{
		Owner: "alice", Grants: []permissions.Grant{{Group: "alice/crew", Perms: permissions.PermRead}},
	}); err != nil {
		t.Fatal(err)
	}
	out := call(t, bob, "list_shared_projects", nil)
	if strings.Contains(out, "alice/default") || !strings.Contains(out, "alice/team") {
		t.Fatalf("list_shared_projects = %q, want alice/team and not alice/default", out)
	}
}

// Deleting a group ends its grants: a later group of the same name
// starts with none, so its members don't inherit the old one's projects.
func TestDeletedGroupLeavesNoGrants(t *testing.T) {
	alice, bob, _ := sharedTeam(t, "rw")
	ctx := context.Background()
	call(t, alice, "add_memory", map[string]any{"content": "team fact: launch is on friday", "project": "team"})
	// A member's project, shared with the owner's group.
	call(t, bob, "create_project", map[string]any{"name": "notes"})
	call(t, bob, "share_project", map[string]any{"project": "notes", "group": "alice/crew", "permission": "r"})
	read := func(conn *remotedb.RemoteMemoryDB, project string) error {
		_, err := conn.CallTool(ctx, "recall_memory", map[string]any{"query": "launch friday", "project": project})
		return err
	}
	if err := read(bob, "alice/team"); err != nil {
		t.Fatalf("bob reads the shared project: %v", err)
	}
	if err := read(alice, "bob/notes"); err != nil {
		t.Fatalf("alice reads bob's shared project: %v", err)
	}

	call(t, alice, "delete_group", map[string]any{"group": "alice/crew"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})

	if err := read(bob, "alice/team"); err == nil {
		t.Error("bob reads alice/team through a new group of the old name; the project was never shared with it")
	}
	if err := read(alice, "bob/notes"); err == nil {
		t.Error("alice reads bob/notes through a new group of the old name; the project was never shared with it")
	}
}

// The batch write holds the same line as add_memory when it runs in
// another account's root: the owner's fact id isn't the writer's to
// confirm, while the writer's own fact is a replay.
func TestBatchWriteLeavesOwnersFactIDs(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	privateID := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "alice private: the price is 42 million"}))
	scope := RequestScope{Root: aliceRoot, User: "bob", Project: "team", CrossUser: true}
	bob := types.CallerIdentity{User: "bob"}
	batch := func(id string) BatchAddOutput {
		t.Helper()
		out, err := AddMemoryBatch(llm.NewMockLLM(), scope, []BatchAddFact{{ID: id, Content: "x"}}, bob)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := batch(privateID); out.Skipped != 1 {
		t.Errorf("under the owner's fact id: %+v, want it skipped", out)
	}
	const bobsID = "00000000-0000-4000-8000-0000000000b0"
	if out := batch(bobsID); out.Stored != 1 {
		t.Fatalf("under a new id: %+v, want it stored", out)
	}
	if out := batch(bobsID); out.Deduped != 1 {
		t.Errorf("bob's retry: %+v, want it deduped", out)
	}
}
