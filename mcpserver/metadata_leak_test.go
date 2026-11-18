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
	if _, ok := got.Metadata["distilled_from"]; ok {
		t.Errorf("provenance ids reached alice's root: %v", got.Metadata)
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
	feed, err := ListFactsSince(l, scope, since, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range feed.Facts {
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
		t.Fatalf("the shared fact is missing from bob's feed: %+v", feed.Facts)
	}

	// alice's own feed keeps her metadata.
	own := RequestScope{User: "alice", Root: alice.Root()}
	mine, err := ListFactsSince(l, own, since, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range mine.Facts {
		if string(f.ID) == id && f.Metadata["redacted_by"] != "share-filter" {
			t.Errorf("alice's own feed lost her metadata: %v", f.Metadata)
		}
	}
}
