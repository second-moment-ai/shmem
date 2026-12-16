package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Metadata scanFact can't decode into map[string]string is dropped
// whole, so sync.OwnFact sees no via marker on it; OwnSpan must count
// such a fact as own too. (The sync package's TestOwnSpanMatchesOwnFact
// covers metadata Add can write; this covers what only older writers
// or imports leave.)
func TestOwnSpanUndecodableMetadata(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	raw := map[string]bool{ // stored metadata → counted as own
		`{"via":"team/proj","n":3}`:        true,  // non-string value: undecodable
		`{"via":"team/proj","tags":["a"]}`: true,  // array value: undecodable
		`["via"]`:                          true,  // not an object
		`not json`:                         true,  // malformed
		`{"via":"team/proj","note":null}`:  false, // null decodes; the marker stands
		`{"via":"team/proj"}`:              false, // a plain replica
		`{"kind":"share-event"}`:           false, // a share event
		`{"shmem_kind":"share-event"}`:     false, // a share event, by its new name
		`{"kind":"share-event","n":3}`:     true,  // undecodable: no kind either
	}
	want := 0
	for meta, own := range raw {
		id := types.NewFactID()
		if err := s.Add(types.Fact{ID: id, Content: "fact", Source: types.SourceUser, Timestamp: time.Now()}); err != nil {
			t.Fatalf("add: %v", err)
		}
		if _, err := s.db.Exec(`UPDATE facts SET metadata = ? WHERE id = ?`, meta, string(id)); err != nil {
			t.Fatalf("set metadata: %v", err)
		}
		f, err := s.Get(id)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if skipped := f.Metadata[ViaKey] != "" || types.IsShareEvent(f.Metadata); skipped == own {
			t.Fatalf("%s: scanFact metadata=%v, test expects own=%v", meta, f.Metadata, own)
		}
		if own {
			want++
		}
	}
	n, _, _, err := s.OwnSpan("", "")
	if err != nil {
		t.Fatalf("own span: %v", err)
	}
	if n != want {
		t.Errorf("OwnSpan counted %d, want %d", n, want)
	}
}
