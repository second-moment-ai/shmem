package sync

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// FactStore.OwnSpan is UploadableFact in SQL; the two must agree on
// every kind of fact a store holds, for every combination of identities.
func TestOwnSpanMatchesOwnFact(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	facts := []struct {
		owner, caller string
		meta          map[string]string
	}{
		{"", "", nil}, // no owner
		{"sam@example.com", "sam@example.com", nil},                                              // the account
		{"sam@laptop", "sam@laptop", nil},                                                        // the author stamp
		{"robin@example.com", "robin@example.com", nil},                                          // a teammate, before via markers
		{"robin@example.com", "robin@example.com", map[string]string{store.ViaKey: "team/proj"}}, // replica
		{"sam@example.com", "sam@example.com", map[string]string{store.ViaKey: "sam/proj"}},      // own replica pulled back
		{"", "", map[string]string{store.ViaKey: ""}},                                            // empty via is no marker
		{"sam@example.com", "", map[string]string{"kind": "share-event"}},
		{"sam@example.com", "sam@example.com", map[string]string{"kind": "share-event", "event": "delete"}},
		{"", "", map[string]string{"kind": "note"}},
	}
	for i, f := range facts {
		if err := s.Add(types.Fact{
			ID:         types.NewFactID(),
			Content:    "fact",
			Source:     types.SourceUser,
			Timestamp:  base.Add(time.Duration(i) * time.Hour),
			CallerUser: f.caller,
			OwnerUser:  f.owner,
			Metadata:   f.meta,
		}); err != nil {
			t.Fatalf("add: %v", err)
		}
	}
	all, err := s.All()
	if err != nil {
		t.Fatalf("all: %v", err)
	}

	ids := []string{"", "sam@example.com", "sam@laptop", "robin@example.com"}
	for _, account := range ids {
		for _, stamp := range ids {
			var want int
			var first, last time.Time
			for _, f := range all {
				if !UploadableFact(f, account, stamp) {
					continue
				}
				want++
				if first.IsZero() || f.Timestamp.Before(first) {
					first = f.Timestamp
				}
				if f.Timestamp.After(last) {
					last = f.Timestamp
				}
			}
			n, gotFirst, gotLast, err := s.OwnSpan(account, stamp)
			if err != nil {
				t.Fatalf("own span: %v", err)
			}
			if n != want || !gotFirst.Equal(first) || !gotLast.Equal(last) {
				t.Errorf("OwnSpan(%q, %q) = %d [%v, %v], UploadableFact gives %d [%v, %v]",
					account, stamp, n, gotFirst, gotLast, want, first, last)
			}
		}
	}
}
