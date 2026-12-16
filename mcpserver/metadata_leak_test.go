package mcpserver

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// shareRedacted inserts a fact the built-in credential filter rewrites
// into ws's root and shares it to target, returning the id that
// landed: the filters' cleaned stand-in.
func shareRedacted(t *testing.T, ws sharingWorkspace, owner, target string) string {
	t.Helper()
	id := types.NewFactID()
	memDB := openRoot(t, ws)
	if _, err := memDB.InsertFact(types.Fact{ID: id, Content: "deploy key AKIAABCDEFGHIJKLMNOP is set",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: owner, OwnerUser: owner,
		Metadata: map[string]string{"distilled_from": "s1,s2"}}); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	res, err := ws.Pub.Share([]string{string(id)}, target)
	if err != nil || len(res.RedactionNotes) != 1 {
		t.Fatalf("share to %s: %v %+v", target, err, res)
	}
	return res.FactIDs[0]
}

// The share filters' marker stays with the author: a redacted fact
// shared into a co-writable space lands in its owner's root without it.
func TestWireDropsRedactedBy(t *testing.T) {
	alice, bob := sharingAccounts(t)
	id := shareRedacted(t, bob, "bob", "alice/team")
	got, err := openRoot(t, alice).Store.Get(types.FactID(id))
	if err != nil || got == nil {
		t.Fatalf("alice's root should hold the fact: %v", err)
	}
	if _, ok := got.Metadata["redacted_by"]; ok {
		t.Errorf("the redaction marker reached alice's root: %v", got.Metadata)
	}
	for _, k := range []string{"distilled_from", "distilled_count"} {
		if _, ok := got.Metadata[k]; ok {
			t.Errorf("provenance %s reached alice's root: %v", k, got.Metadata)
		}
	}
	mine, _ := openRoot(t, bob).Store.Get(types.FactID(id))
	if mine == nil || mine.Metadata["redacted_by"] != "share-filter" {
		t.Errorf("bob's own copy should keep the marker: %+v", mine)
	}
}

// list_facts_since read across users is fenced like get_facts: a
// grantee's feed carries no private metadata and no other project.
func TestListFactsSinceCrossUserFencesMetadata(t *testing.T) {
	alice, _ := sharingAccounts(t)
	l := newTestLLM()
	id := shareRedacted(t, alice, "alice", "team")
	since := time.Now().Add(-time.Hour).Format(time.RFC3339Nano)

	scope := RequestScope{User: "bob", Project: "alice/team"}
	if err := checkPermission(&scope, "r"); err != nil {
		t.Fatal(err)
	}
	byTime, err := ListFactsSince(l, scope, since, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Paged by arrival too: the same feed, the same fence.
	zero := int64(0)
	byArrival, err := ListFactsSince(l, scope, since, &zero, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(byArrival.Facts) == 0 || byArrival.NextSeq == nil {
		t.Fatalf("arrival-paged feed came back empty or unpaged: %+v", byArrival)
	}
	found := false
	for _, f := range append(byTime.Facts, byArrival.Facts...) {
		if string(f.ID) == id {
			found = true
		}
		for _, k := range []string{"redacted_by", "distilled_from", "via"} {
			if _, ok := f.Metadata[k]; ok {
				t.Errorf("bob's feed shows %s on %s: %v", k, f.ID, f.Metadata)
			}
		}
		if f.Project != "team" || f.DedupKey != "" {
			t.Errorf("bob's feed isn't fenced: project %q dedup %q", f.Project, f.DedupKey)
		}
	}
	if !found {
		t.Fatalf("the shared fact is missing from bob's feed: %+v", byTime.Facts)
	}

	// alice's own feed keeps her metadata, and she can filter on it.
	own := RequestScope{User: "alice", Root: alice.Root(), Meta: types.MetaFilter{"redacted_by": {"share-filter"}}}
	mine, err := ListFactsSince(l, own, since, nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, f := range mine.Facts {
		if string(f.ID) == id {
			found = true
			if f.Metadata["redacted_by"] != "share-filter" {
				t.Errorf("alice's own feed lost her metadata: %v", f.Metadata)
			}
		}
	}
	if !found {
		t.Fatalf("alice's filter on her own key should find the fact: %+v", mine.Facts)
	}

	// bob can't filter on a key he can't see: whether facts come back
	// would reveal alice's value.
	probe := RequestScope{User: "bob", Project: "alice/team", Meta: types.MetaFilter{"redacted_by": {"share-filter"}}}
	if err := checkPermission(&probe, "r"); err != nil {
		t.Fatal(err)
	}
	for _, after := range []*int64{nil, &zero} {
		got, err := ListFactsSince(l, probe, since, after, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Facts) != 0 {
			t.Errorf("bob's filter on alice's private key matched %d fact(s)", len(got.Facts))
		}
	}
}

// A reader in another account filters only on keys it can see; any
// other key matches nothing.
func TestFenceMetaFilter(t *testing.T) {
	m := types.MetaFilter{"shared.branch": {"dev"}, "kind": {"decision"}, "stamp_repo": {"github.com/acme/x"}}
	got := fenceMetaFilter(m)
	if len(got["shared.branch"]) != 1 || len(got["kind"]) != 1 || len(got["stamp_repo"]) != 0 {
		t.Errorf("fenced filter = %v", got)
	}
	if len(m["stamp_repo"]) != 1 {
		t.Errorf("the caller's filter was changed: %v", m)
	}
	if got.Matches(map[string]string{"shared.branch": "dev", "kind": "decision", "stamp_repo": "github.com/acme/x"}) {
		t.Error("a fenced key should match nothing")
	}
}

// A fact shared as written into another user's space carries what it is
// (an imported record's url), and none of how its author captured it.
func TestWireKeepsOnlyTravellingMetadata(t *testing.T) {
	alice, bob := sharingAccounts(t)
	id := types.NewFactID()
	memDB := openRoot(t, bob)
	if _, err := memDB.InsertFact(types.Fact{ID: id, Content: "PR 7 fixes the retry cap",
		Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "bob", OwnerUser: "bob",
		Metadata: map[string]string{"session_id": "sess-1", "turn_idx": "4", "conversation_id": "c-1",
			"composer_name": "chat", "imported_from": "github", "stamp_repo": "github.com/acme/private",
			"stamp_host": "bob-laptop", "source_file": "/home/user/x.md",
			"url": "https://example.com/pr/7", "number": "7", "type": "pr",
			"branch": "release-2", "shared.branch": "release-2"}}); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	if _, err := bob.Pub.Share([]string{string(id)}, "alice/team"); err != nil {
		t.Fatal(err)
	}
	got, err := openRoot(t, alice).Store.Get(id)
	if err != nil || got == nil {
		t.Fatalf("alice's root should hold the fact: %v", err)
	}
	for _, k := range []string{"session_id", "turn_idx", "conversation_id", "composer_name", "imported_from", "stamp_repo", "stamp_host", "source_file", "branch"} {
		if _, ok := got.Metadata[k]; ok {
			t.Errorf("bob's %s reached alice's root: %v", k, got.Metadata)
		}
	}
	if got.Metadata["url"] != "https://example.com/pr/7" || got.Metadata["number"] != "7" || got.Metadata["type"] != "pr" {
		t.Errorf("the record's own fields should travel: %v", got.Metadata)
	}
	if got.Metadata["shared.branch"] != "release-2" {
		t.Errorf("a key bob marked shared should travel: %v", got.Metadata)
	}
}

// A co-writable write straight into another user's project keeps only
// what may cross accounts: the writer's capture bookkeeping stays out.
func TestCrossUserWriteKeepsOnlyTravellingMetadata(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	id := types.NewFactID()
	if _, err := AddMemoryFull(l, writer, "taylor's note in dan's project", "user", types.CallerIdentity{User: "taylor"},
		map[string]string{"session_id": "s", "turn_idx": "2", "conversation_id": "c", "composer_name": "n", "kind": "decision",
			"branch": "b", "shared.branch": "b"},
		string(id), "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	got, err := GetFactsSrv(l, RequestScope{Owner: "dan"}, []string{string(id)})
	if err != nil || len(got.Facts) != 1 {
		t.Fatalf("get: %v %+v", err, got)
	}
	meta := got.Facts[0].Metadata
	for _, k := range []string{"session_id", "turn_idx", "conversation_id", "composer_name", "branch"} {
		if _, ok := meta[k]; ok {
			t.Errorf("taylor's %s landed in dan's root: %v", k, meta)
		}
	}
	if meta["kind"] != "decision" || meta["shared.branch"] != "b" || meta["caller_user"] != "taylor" {
		t.Errorf("travelling keys and identity should be kept: %v", meta)
	}
}

// Replication into another account's project (a write grant on it) keeps
// only metadata that may cross accounts, as any write there does: of
// shmem's own keys, a share event's kind alone, so a teammate can't set
// a read label or other shmem_ key in the owner's root. Single and batch
// writes alike.
func TestCrossUserReplicationKeepsNoShmemKeys(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	writer := RequestScope{Owner: "sam", User: "taylor", CrossUser: true, Project: "team"}
	meta := func(kind string) map[string]string {
		return map[string]string{types.MetaKind: kind, types.MetaCapture: "add_memory", types.MetaEditedFrom: "x", "kind": "note"}
	}
	single, batched := types.NewFactID(), types.NewFactID()
	event := types.NewFactID()
	if _, err := AddMemoryFull(l, writer, "taylor's note in sam's project", "user", types.CallerIdentity{User: "taylor"},
		meta("read"), string(single), "k1", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := AddMemoryFull(l, writer, "[share-event] share 1 fact(s) by taylor", "tool", types.CallerIdentity{User: "taylor"},
		meta(types.KindShareEvent), string(event), "k2", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if out, err := AddMemoryBatch(l, writer, []BatchAddFact{{ID: string(batched), Content: "taylor's batched note", Source: "user", DedupKey: "k3", Metadata: meta("read")}},
		types.CallerIdentity{User: "taylor"}); err != nil || out.Stored != 1 {
		t.Fatalf("batch: %+v %v", out, err)
	}
	got, err := GetFactsSrv(l, RequestScope{Owner: "sam"}, []string{string(single), string(batched), string(event)})
	if err != nil || len(got.Facts) != 3 {
		t.Fatalf("get: %v %+v", err, got)
	}
	for _, f := range got.Facts {
		wantKind := ""
		if f.ID == event {
			wantKind = types.KindShareEvent
		}
		if f.Metadata[types.MetaKind] != wantKind || f.Metadata[types.MetaCapture] != "" || f.Metadata[types.MetaEditedFrom] != "" {
			t.Errorf("%q landed in sam's root with %v; want shmem_kind %q and no other shmem_ key", f.Content, f.Metadata, wantKind)
		}
		if f.Metadata["kind"] != "note" {
			t.Errorf("%q lost the writer's travelling kind: %v", f.Content, f.Metadata)
		}
	}
}

// A fact pushed with its membership into another account's project keeps
// only metadata that may cross accounts: shmem_kind crosses as
// share-event alone, and no other shmem_ key reaches the owner's root.
func TestCrossUserMembershipPayloadKeepsNoShmemKeys(t *testing.T) {
	isolateProjectEnv(t)
	l := newTestLLM()
	writer := RequestScope{Owner: "sam", User: "taylor", CrossUser: true, Project: "team"}
	event, note := types.NewFactID(), types.NewFactID()
	for id, kind := range map[types.FactID]string{event: types.KindShareEvent, note: "anything"} {
		if _, err := AddMembershipSrv(l, writer, string(id), "team", &MembershipFactPayload{
			Content: "taylor's " + kind + " fact", Source: "tool", CallerUser: "taylor",
			Metadata: map[string]string{types.MetaKind: kind, types.MetaCapture: "add_memory", types.MetaEditedFrom: "x"},
		}); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	got, err := GetFactsSrv(l, RequestScope{Owner: "sam"}, []string{string(event), string(note)})
	if err != nil || len(got.Facts) != 2 {
		t.Fatalf("get: %v %+v", err, got)
	}
	for _, f := range got.Facts {
		want := ""
		if f.ID == event {
			want = types.KindShareEvent
		}
		if f.Metadata[types.MetaKind] != want || f.Metadata[types.MetaCapture] != "" || f.Metadata[types.MetaEditedFrom] != "" {
			t.Errorf("%q landed in sam's root with %v; want shmem_kind %q and no other shmem_ key", f.Content, f.Metadata, want)
		}
	}
}
