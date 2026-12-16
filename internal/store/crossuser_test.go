package store

import (
	"reflect"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestCrossUserMetadataAllowlists(t *testing.T) {
	meta := map[string]string{
		// what the fact is
		"kind": "share-event", types.MetaKind: "share-event", "fact_ids": "a,b", "title": "t", "url": "https://example.com/pr/1", "labels": "bug",
		types.MetaNarrated: "true", "narration_title": "h",
		// the writer's own keys: marked to travel, or not
		"shared.branch": "dev", "branch": "dev", "shared.": "empty name",
		// how it was captured
		"session_id": "s", "turn_idx": "3", "conversation_id": "c", "composer_name": "n", "imported_from": "claude",
		"source_file": "/home/user/notes.md", "stamp_repo": "github.com/acme/x", "stamp_host": "laptop",
		// the author's private trail
		"distilled_from": "x,y", "distilled_count": "2", types.MetaEditedFrom: "x", types.LegacyMetaEditedFrom: "x", "redacted_by": "share-filter", ViaKey: ViaPull, "dedup_key": "k",
		// placement keys the receiving server reads
		AuthorStampKey: "alice@laptop", ReplicaClaimKey: "true",
	}
	wantAudience := map[string]string{"kind": "share-event", types.MetaKind: "share-event", "fact_ids": "a,b", "title": "t", "url": "https://example.com/pr/1", "labels": "bug", types.MetaNarrated: "true", "shared.branch": "dev"}
	if got := AudienceMetadata(meta); !reflect.DeepEqual(got, wantAudience) {
		t.Errorf("AudienceMetadata = %v\nwant %v", got, wantAudience)
	}
	wantWire := map[string]string{AuthorStampKey: "alice@laptop", ReplicaClaimKey: "true"}
	for k, v := range wantAudience {
		wantWire[k] = v
	}
	if got := WireMetadata(meta); !reflect.DeepEqual(got, wantWire) {
		t.Errorf("WireMetadata = %v\nwant %v", got, wantWire)
	}
	if WireMetadata(map[string]string{"session_id": "s"}) != nil || AudienceMetadata(nil) != nil {
		t.Error("nothing allowed should be nil")
	}
}

// shmem_kind crosses accounts for a share event alone: a read's label,
// or any other value, stays with its owner, and a writer in another
// account cannot set it in the owner's root.
func TestCrossUserShmemKindTravelsForShareEventsOnly(t *testing.T) {
	for v, want := range map[string]bool{types.KindShareEvent: true, "read": false, "anything": false} {
		meta := map[string]string{types.MetaKind: v}
		if _, got := AudienceMetadata(meta)[types.MetaKind]; got != want {
			t.Errorf("AudienceMetadata keeps shmem_kind=%s = %v, want %v", v, got, want)
		}
		if _, got := WireMetadata(meta)[types.MetaKind]; got != want {
			t.Errorf("WireMetadata keeps shmem_kind=%s = %v, want %v", v, got, want)
		}
		if got := TravelsEntry(types.MetaKind, v); got != want {
			t.Errorf("TravelsEntry(shmem_kind, %s) = %v, want %v", v, got, want)
		}
	}
	if Visible(types.MetaKind) {
		t.Error("shmem_kind is visible as a key, so a filter on it would read other values across accounts")
	}
}
