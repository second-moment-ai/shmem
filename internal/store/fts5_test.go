package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func addFact(t *testing.T, s *FactStore, id, content string, src types.Source) {
	t.Helper()
	if err := s.Add(types.Fact{
		ID:        types.FactID(id),
		Content:   content,
		Source:    src,
		Timestamp: time.Date(2024, 6, 15, 10, 30, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Add %s: %v", id, err)
	}
}

func TestFTS5_SyncOnInsertAndDelete(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	addFact(t, s, "f1", "the quick brown fox jumps", types.SourceUser)
	addFact(t, s, "f2", "python programming tutorial", types.SourceLLM)

	// Insert trigger populated the index.
	hits, err := s.KeywordSearch(`"fox"`, 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "f1" {
		t.Fatalf("MATCH fox: got %+v, want [f1]", hits)
	}

	// Porter stemming: "jumping" query should match stored "jumps".
	if hits, _ := s.KeywordSearch(`"jumping"`, 10); len(hits) != 1 || hits[0].ID != "f1" {
		t.Errorf("porter stem jumping→jumps: got %+v", hits)
	}

	// Delete trigger removes it from the index.
	if _, err := s.Delete("f1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if hits, _ := s.KeywordSearch(`"fox"`, 10); len(hits) != 0 {
		t.Errorf("after delete, MATCH fox should be empty, got %+v", hits)
	}
}

func TestFTS5_BackfillExistingCorpus(t *testing.T) {
	dir := tempDir(t)

	// Simulate a pre-FTS5 corpus: open, add facts, then drop the fts index
	// + triggers to mimic a DB written before this migration existed.
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addFact(t, s, "a", "gardening tips for spring tomatoes", types.SourceUser)
	addFact(t, s, "b", "quantum physics lecture notes", types.SourceUser)
	for _, stmt := range []string{
		`DROP TRIGGER facts_fts_ai`, `DROP TRIGGER facts_fts_ad`,
		`DROP TRIGGER facts_fts_au`, `DROP TABLE facts_fts`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("teardown %q: %v", stmt, err)
		}
	}
	s.Close()

	// Reopen: migrateFTS5 must recreate the index and backfill from facts.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	hits, err := s2.KeywordSearch(`"tomatoes"`, 10)
	if err != nil {
		t.Fatalf("search after backfill: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "a" {
		t.Fatalf("backfill: MATCH tomatoes got %+v, want [a]", hits)
	}
}

func TestKeywordMatchIDs(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addFact(t, s, "a", "edit pkg/mod/file.go today", types.SourceUser)
	addFact(t, s, "b", "pkg/mod/file.go again", types.SourceUser)
	addFact(t, s, "c", "pkg mod file go words apart", types.SourceUser)
	addFact(t, s, "d", "nothing here", types.SourceUser)
	ids, err := s.KeywordMatchIDs(`"pkg mod file go"`, 10)
	if err != nil || len(ids) != 3 {
		t.Fatalf("phrase: %v %v", ids, err)
	}
	if ids, _ := s.KeywordMatchIDs(`"pkg mod file go"`, 2); len(ids) != 2 {
		t.Fatalf("limit: %v", ids)
	}
	if ids, _ := s.KeywordMatchIDs(`"absent"`, 2); len(ids) != 0 {
		t.Fatalf("absent: %v", ids)
	}
	if ids, _ := s.KeywordMatchIDs("", 2); ids != nil {
		t.Fatalf("empty: %v", ids)
	}
}
