package mcpserver

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// addTestFact inserts one fact with an explicit id and identity,
// returning the id.
func addTestFact(t *testing.T, scope RequestScope, content, user string) types.FactID {
	t.Helper()
	l := newTestLLM()
	id := types.NewFactID()
	_, err := AddMemoryFull(l, scope, content, "user",
		types.CallerIdentity{User: user}, nil, string(id), "", time.Time{})
	if err != nil {
		t.Fatalf("AddMemoryFull: %v", err)
	}
	return id
}

func TestAddMemoryPreservesClientID(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()

	id := types.NewFactID()
	result, err := AddMemoryFull(l, RequestScope{}, "identity rides the wire", "user",
		types.CallerIdentity{}, nil, string(id), "", time.Time{})
	if err != nil {
		t.Fatalf("AddMemoryFull: %v", err)
	}
	if !strings.Contains(result, string(id)) {
		t.Errorf("stored id not preserved: %s", result)
	}

	// Replay with the same id is a no-op success, not a duplicate.
	result, err = AddMemoryFull(l, RequestScope{}, "identity rides the wire", "user",
		types.CallerIdentity{}, nil, string(id), "", time.Time{})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !strings.Contains(result, "already stored") {
		t.Errorf("replay should fold into the existing row: %s", result)
	}

	// Garbage ids are rejected at the trust boundary.
	if _, err := AddMemoryFull(l, RequestScope{}, "x", "user",
		types.CallerIdentity{}, nil, "../../etc/passwd", "", time.Time{}); err == nil {
		t.Error("invalid fact id should be rejected")
	}
}

func TestMembershipConflictSemantics(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	scope := RequestScope{}

	id := addTestFact(t, scope, "the burst clamp bug", "dan")

	// Share: first writer wins…
	if _, err := AddMembershipSrv(l, scope, string(id), "team-memories", nil); err != nil {
		t.Fatalf("first add_membership: %v", err)
	}
	// …second writer fails loudly.
	if _, err := AddMembershipSrv(l, scope, string(id), "team-memories", nil); err == nil ||
		!strings.Contains(err.Error(), "already in project") {
		t.Errorf("second add_membership should conflict, got %v", err)
	}

	// A membership for a fact the root doesn't hold is rejected.
	if _, err := AddMembershipSrv(l, scope, string(types.NewFactID()), "team-memories", nil); err == nil {
		t.Error("membership for a missing fact should be rejected")
	}

	rows, err := ListMembershipsSinceSrv(l, scope, time.Unix(0, 0).Format(time.RFC3339Nano), 0)
	if err != nil {
		t.Fatalf("list_memberships_since: %v", err)
	}
	if len(rows.Memberships) != 1 || rows.Memberships[0].Project != "team-memories" {
		t.Fatalf("expected 1 membership in team-memories, got %+v", rows.Memberships)
	}

	// Unshare: first retraction wins…
	if _, err := RemoveMembershipSrv(l, scope, string(id), "team-memories"); err != nil {
		t.Fatalf("remove_membership: %v", err)
	}
	// …second fails loudly.
	if _, err := RemoveMembershipSrv(l, scope, string(id), "team-memories"); err == nil ||
		!strings.Contains(err.Error(), "not in project") {
		t.Errorf("second remove_membership should conflict, got %v", err)
	}
}

func TestRemoveMembershipRefcountsWireReplicas(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()

	// This root belongs to dan. Taylor's fact arrives the way real
	// shares do — over the wire, with its bytes in the payload (the
	// server stamps the replica marker); dan's own fact is a plain
	// local write with no marker.
	owner := RequestScope{Owner: "dan"}
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	foreign := types.NewFactID()
	if _, err := AddMembershipSrv(l, writer, string(foreign), "team-memories", &MembershipFactPayload{
		Content: "taylor's shared note", Source: "user", CallerUser: "taylor",
	}); err != nil {
		t.Fatalf("wire share: %v", err)
	}
	own := addTestFact(t, owner, "dan's own note", "dan")
	if _, err := AddMembershipSrv(l, owner, string(own), "team-memories", nil); err != nil {
		t.Fatalf("add_membership: %v", err)
	}

	// Retracting taylor's fact removes its last membership here — the
	// replica bytes go too.
	result, err := RemoveMembershipSrv(l, owner, string(foreign), "team-memories")
	if err != nil {
		t.Fatalf("remove foreign: %v", err)
	}
	if !strings.Contains(result, "bytes deleted") {
		t.Errorf("wire replica should be deleted: %s", result)
	}
	if got, gerr := GetFactsSrv(l, owner, []string{string(foreign)}); gerr == nil && len(got.Facts) != 0 {
		t.Errorf("replica bytes should be gone, got %+v", got.Facts)
	}

	// Dan's own fact survives losing its last membership — it just
	// returns to the default project. No marker, never deleted.
	if _, err := RemoveMembershipSrv(l, owner, string(own), "team-memories"); err != nil {
		t.Fatalf("remove own: %v", err)
	}
	got, err := GetFactsSrv(l, owner, []string{string(own)})
	if err != nil || len(got.Facts) != 1 {
		t.Fatalf("own fact must survive membership loss: %v %+v", err, got)
	}
}

// An owner's first share can carry a fact that has not been pushed yet.
// Those bytes are the owner's, so retracting the fact from its last
// space must not delete it from the owner's root (#519) — even when it
// carries another device's owner stamp. A replica the owner re-shares
// from someone else's space is flagged by the client and stays
// refcounted.
func TestAddMembershipOwnPayloadIsNotAReplica(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	owner := RequestScope{User: "dan"}

	own := types.NewFactID()
	if _, err := AddMembershipSrv(l, owner, string(own), "team-memories", &MembershipFactPayload{
		Content: "dan's unpushed note", Source: "user", CallerUser: "dan@oldbox", OwnerUser: "dan@oldbox",
		Metadata: map[string]string{"via": "sweep", "replica": "false"}, // client-sent markers are discarded
	}); err != nil {
		t.Fatalf("share own: %v", err)
	}
	reshared := types.NewFactID()
	if _, err := AddMembershipSrv(l, owner, string(reshared), "team-memories", &MembershipFactPayload{
		Content: "taylor's note dan pulled", Source: "user", CallerUser: "taylor", OwnerUser: "taylor",
		Metadata: map[string]string{store.ReplicaClaimKey: "true"},
	}); err != nil {
		t.Fatalf("re-share replica: %v", err)
	}

	stored, err := GetFactsSrv(l, owner, []string{string(own)})
	if err != nil || len(stored.Facts) != 1 {
		t.Fatalf("get own: %v %+v", err, stored)
	}
	for _, k := range []string{store.ViaKey, store.ReplicaClaimKey} {
		if v, ok := stored.Facts[0].Metadata[k]; ok {
			t.Errorf("own fact stored with %s=%q; the marker and the client's claim must not persist", k, v)
		}
	}

	for _, id := range []types.FactID{own, reshared} {
		if _, err := RemoveMembershipSrv(l, owner, string(id), "team-memories"); err != nil {
			t.Fatalf("retract %s: %v", id, err)
		}
	}
	if got, err := GetFactsSrv(l, owner, []string{string(own)}); err != nil || len(got.Facts) != 1 {
		t.Errorf("owner's own fact must survive its last retraction: %v %+v", err, got)
	}
	if got, err := GetFactsSrv(l, owner, []string{string(reshared)}); err == nil && len(got.Facts) != 0 {
		t.Errorf("re-shared replica should be refcount-deleted, got %+v", got.Facts)
	}
}

func TestAddMembershipCrossUserRequiresPossession(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()

	// Dan's private fact — retracted or never shared; taylor knows only
	// its id (e.g. from a tombstone event's fact_ids).
	owner := RequestScope{Owner: "dan"}
	private := addTestFact(t, owner, "dan's private capture", "dan")

	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}

	// Bare-id attach is refused: a membership is a read capability, so
	// planting one would convert a write grant into read access over
	// the whole root.
	if _, err := AddMembershipSrv(l, writer, string(private), "team-memories", nil); err == nil ||
		!strings.Contains(err.Error(), "without its content") {
		t.Fatalf("bare-id cross-user attach must be refused, got %v", err)
	}
	// Wrong bytes are refused too.
	if _, err := AddMembershipSrv(l, writer, string(private), "team-memories", &MembershipFactPayload{
		Content: "a guess", Source: "user", CallerUser: "taylor",
	}); err == nil {
		t.Fatal("attach with mismatched content must be refused")
	}
	// Matching bytes aren't enough for the owner's fact: a reader who
	// saw it could put back what the owner retracted, or carry it to a
	// wider audience. Where the owner's facts go is the owner's call.
	if _, err := AddMembershipSrv(l, writer, string(private), "team-memories", &MembershipFactPayload{
		Content: "dan's private capture", Source: "user", CallerUser: "taylor",
	}); err == nil || !strings.Contains(err.Error(), "isn't yours") {
		t.Fatalf("attaching the owner's fact must be refused, got %v", err)
	}
	// The caller's own fact, already in the owner's root (shared into
	// one project), can be attached to another with its bytes.
	mine := addTestFact(t, owner, "taylor's shared note", "taylor")
	if _, err := AddMembershipSrv(l, writer, string(mine), "team-memories", &MembershipFactPayload{
		Content: "taylor's shared note", Source: "user", CallerUser: "taylor",
	}); err != nil {
		t.Fatalf("attaching the caller's own fact should pass: %v", err)
	}
	// The root owner still attaches bare ids freely.
	own2 := addTestFact(t, owner, "another dan fact", "dan")
	if _, err := AddMembershipSrv(l, owner, string(own2), "team-memories", nil); err != nil {
		t.Fatalf("owner bare-id attach should pass: %v", err)
	}
}

func TestAddMembershipRejectsAttributionSpoof(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()

	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}

	// A cross-user push may only attribute a fact to the pusher — not
	// the owner, and not an arbitrary third party.
	for _, spoof := range []string{"dan", "carol"} {
		if _, err := AddMembershipSrv(l, writer, string(types.NewFactID()), "team-memories", &MembershipFactPayload{
			Content: "planted as " + spoof, Source: "user", CallerUser: spoof,
		}); err == nil || !strings.Contains(err.Error(), "attributed to you") {
			t.Fatalf("attribution spoof as %q must be refused, got %v", spoof, err)
		}
	}

	// The pusher's own name is fine, and an empty CallerUser normalizes
	// to the pusher.
	for _, ok := range []string{"taylor", ""} {
		id := types.NewFactID()
		if _, err := AddMembershipSrv(l, writer, string(id), "team-memories", &MembershipFactPayload{
			Content: "taylor's own note " + string(id), Source: "user", CallerUser: ok,
		}); err != nil {
			t.Fatalf("attribution to the pusher (%q) should pass: %v", ok, err)
		}
		got, _ := GetFactsSrv(l, RequestScope{Owner: "dan"}, []string{string(id)})
		if len(got.Facts) != 1 || got.Facts[0].CallerUser != "taylor" {
			t.Errorf("pushed fact should be attributed to taylor, got %+v", got.Facts)
		}
	}
}

func TestCrossUserDeleteIsUnshareScoped(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	l := newTestLLM()

	// Dan's fact lives in BOTH a shared space and a private project.
	owner := RequestScope{Owner: "dan"}
	id := addTestFact(t, owner, "dan's fact in two places", "dan")
	for _, proj := range []string{"team-memories", "private-notes"} {
		if _, err := AddMembershipSrv(l, owner, string(id), proj, nil); err != nil {
			t.Fatal(err)
		}
	}

	// A cross-user rw grantee's delete reaches exactly the granted
	// project: the membership there goes, everything else stays.
	grantee := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	if _, err := DeleteMemory(l, grantee, []string{string(id)}); err != nil {
		t.Fatalf("cross-user delete: %v", err)
	}
	got, err := GetFactsSrv(l, owner, []string{string(id)})
	if err != nil || len(got.Facts) != 1 {
		t.Fatalf("owner's fact bytes must survive a cross-user delete: %v %+v", err, got)
	}
	rows, err := ListMembershipsSinceSrv(l, owner, "1970-01-01T00:00:00Z", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range rows.Memberships {
		if m.Project == "team-memories" {
			t.Errorf("granted-project membership should be removed, got %+v", m)
		}
	}
	found := false
	for _, m := range rows.Memberships {
		if m.Project == "private-notes" {
			found = true
		}
	}
	if !found {
		t.Error("private-notes membership must survive the cross-user delete")
	}
}

func TestGetFactsCrossUserSanitizesMetadata(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()

	owner := RequestScope{Owner: "dan"}
	id := types.NewFactID()
	if _, err := AddMemoryFull(l, owner, "distilled brief", "llm", types.CallerIdentity{User: "dan"},
		map[string]string{"distilled_from": "a,b,c", "kind": "note"}, string(id), "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	// The fact's OLDEST membership is a private project; it's also shared
	// into team-memories. A cross-user reader must not learn the private
	// project's name via the computed Fact.Project.
	if _, err := AddMembershipSrv(l, owner, string(id), "secret-notes", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := AddMembershipSrv(l, owner, string(id), "team-memories", nil); err != nil {
		t.Fatal(err)
	}

	reader := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	got, err := GetFactsSrv(l, reader, []string{string(id)})
	if err != nil || len(got.Facts) != 1 {
		t.Fatalf("read: %v", err)
	}
	if got.Facts[0].Metadata["distilled_from"] != "" {
		t.Error("provenance ids must not cross the trust boundary")
	}
	if got.Facts[0].Metadata["kind"] != "note" {
		t.Error("audience-safe keys should survive")
	}
	if got.Facts[0].Project != "team-memories" {
		t.Errorf("cross-user Project must be fenced to the granted project, leaked %q", got.Facts[0].Project)
	}

	// The owner's own reads keep full metadata.
	mine, err := GetFactsSrv(l, owner, []string{string(id)})
	if err != nil || mine.Facts[0].Metadata["distilled_from"] != "a,b,c" {
		t.Errorf("own reads must keep provenance: %v %+v", err, mine.Facts)
	}
}

func TestGetFactsCrossUserFence(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	scope := RequestScope{}

	inside := addTestFact(t, scope, "shared into the space", "dan")
	outside := addTestFact(t, scope, "private", "dan")
	if _, err := AddMembershipSrv(l, scope, string(inside), "team-memories", nil); err != nil {
		t.Fatal(err)
	}

	// A cross-user reader fenced to team-memories sees members only.
	reader := RequestScope{CrossUser: true, Project: "team-memories", User: "taylor", Owner: "dan"}
	got, err := GetFactsSrv(l, reader, []string{string(inside)})
	if err != nil || len(got.Facts) != 1 {
		t.Fatalf("member fact should be readable: %v", err)
	}
	if _, err := GetFactsSrv(l, reader, []string{string(outside)}); err == nil {
		t.Error("non-member fact must be fenced from cross-user reads")
	}
}

// A page boundary that lands inside a group of same-timestamp
// memberships must not drop any: the store tie-extends the page and the
// server must not re-truncate it (the next pull's ts>cursor would
// exclude the dropped rows forever).
func TestListMembershipsSincePagesTiesSafely(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	owner := RequestScope{Owner: "dan"}

	// AddBatch stamps every membership in the batch with one timestamp,
	// so a mid-batch page boundary is exactly the tie case.
	const n = 30
	ids := make(map[string]bool, n)
	batch := make([]BatchAddFact, n)
	for i := 0; i < n; i++ {
		id := types.NewFactID()
		ids[string(id)] = true
		batch[i] = BatchAddFact{ID: string(id), Content: "f", Source: "user", Project: "team-memories"}
	}
	if _, err := AddMemoryBatch(l, owner, batch, types.CallerIdentity{}); err != nil {
		t.Fatal(err)
	}

	// Page through with a small limit and collect every fact id seen,
	// mirroring the sweep's cursor advance.
	seen := map[string]bool{}
	cursor := "1970-01-01T00:00:00Z"
	for pulls := 0; pulls < 100; pulls++ {
		out, err := ListMembershipsSinceSrv(l, owner, cursor, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range out.Memberships {
			seen[string(m.FactID)] = true
		}
		if !out.HasMore || len(out.Memberships) == 0 {
			break
		}
		cursor = out.NextSince
	}
	if len(seen) != n {
		t.Errorf("paged sweep saw %d of %d memberships — tie rows lost at a page boundary", len(seen), n)
	}
}
