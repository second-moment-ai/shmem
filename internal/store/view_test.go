package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func addViewException(t *testing.T, s *FactStore, id, key, who, text string) {
	t.Helper()
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	if err := s.Add(types.Fact{ID: types.FactID(id), Content: text, Source: types.SourceUser, Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	err := s.ApplyView([]ViewUpdate{{Key: key, Exceptions: []ViewException{
		{FactID: types.FactID(id), Kind: "rule", Who: who, Text: text, Verbatim: true, Timestamp: at},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestViewExceptionSearchFollowsWritesAndDeletes(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnsureView(); err != nil {
		t.Fatal(err)
	}
	addViewException(t, s, "a1", "scope:timing", "Ann (Acme)", "Measure durations with time.monotonic().")
	addViewException(t, s, "a2", "scope:csv", "Bo (Globex)", "Use semicolons as the CSV delimiter.")
	hits, err := s.SearchViewExceptions(`"durations" OR "acme"`, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %v, want the timing rule alone", hits)
	}
	if _, err := s.Delete("a1"); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.SearchViewExceptions(`"durations"`, "", 10); len(hits) != 0 {
		t.Errorf("deleted fact's exception still found: %v", hits)
	}
}

// A view built before the exceptions' index existed gets it, filled from
// the exceptions already there, the next time the view is opened.
func TestViewExceptionSearchBackfillsOldView(t *testing.T) {
	s := newTestStore(t)
	if err := s.EnsureView(); err != nil {
		t.Fatal(err)
	}
	addViewException(t, s, "a1", "scope:csv", "Bo (Globex)", "Use semicolons as the CSV delimiter.")
	for _, stmt := range []string{
		`DROP TRIGGER view_exceptions_fts_ai`, `DROP TRIGGER view_exceptions_fts_ad`,
		`DROP TRIGGER view_exceptions_fts_au`, `DROP TABLE view_exceptions_fts`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := s.HasViewSearch(); ok {
		t.Fatal("index still there")
	}
	if err := s.EnsureView(); err != nil {
		t.Fatal(err)
	}
	hits, err := s.SearchViewExceptions(`"semicolons"`, "", 10)
	if err != nil || len(hits) != 1 {
		t.Errorf("after backfill: %v, %v; want the existing exception", hits, err)
	}
}
