package store

import (
	"database/sql"
	"testing"
)

// TestRetrievals_TableExists verifies the migration created the
// retrievals table with the expected shape on a fresh Open.
func TestRetrievals_TableExists(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	var name string
	err = s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='retrievals'`).Scan(&name)
	if err != nil {
		t.Fatalf("retrievals table missing: %v", err)
	}
	if name != "retrievals" {
		t.Errorf("got table name %q, want retrievals", name)
	}
}

// TestRetrievals_MigrationIdempotent re-runs the migration on an
// already-migrated DB and confirms it doesn't error.
func TestRetrievals_MigrationIdempotent(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if err := migrateRetrievals(s.db); err != nil {
		t.Fatalf("second migrateRetrievals call failed: %v", err)
	}
	s.Close()

	// Reopening should also succeed (full createTables runs again).
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	s2.Close()
}

func TestLogRetrieval_WritesRow(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.LogRetrieval("recall", "fact-abc", "where were we", "alice@host", "claude-code"); err != nil {
		t.Fatalf("LogRetrieval failed: %v", err)
	}

	var (
		factID, eventType, callerUser, callerAgent string
		queryString                                sql.NullString
	)
	err = s.db.QueryRow(
		`SELECT fact_id, query_string, event_type, caller_user, caller_agent FROM retrievals`,
	).Scan(&factID, &queryString, &eventType, &callerUser, &callerAgent)
	if err != nil {
		t.Fatalf("select failed: %v", err)
	}
	if factID != "fact-abc" {
		t.Errorf("fact_id = %q, want fact-abc", factID)
	}
	if !queryString.Valid || queryString.String != "where were we" {
		t.Errorf("query_string = %v, want \"where were we\"", queryString)
	}
	if eventType != "recall" {
		t.Errorf("event_type = %q, want recall", eventType)
	}
	if callerUser != "alice@host" {
		t.Errorf("caller_user = %q, want alice@host", callerUser)
	}
	if callerAgent != "claude-code" {
		t.Errorf("caller_agent = %q, want claude-code", callerAgent)
	}
}

func TestLogRetrievals_BatchWritesAllRows(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ids := []string{"f1", "f2", "f3"}
	if err := s.LogRetrievals("ask", ids, "what did we ship", "alice@host", "claude-code"); err != nil {
		t.Fatalf("LogRetrievals failed: %v", err)
	}

	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM retrievals`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(ids) {
		t.Errorf("got %d rows, want %d", count, len(ids))
	}

	// Every row should share the same query_string and event_type.
	rows, err := s.db.Query(`SELECT fact_id, query_string, event_type FROM retrievals ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var seen []string
	for rows.Next() {
		var (
			factID, eventType string
			queryString       sql.NullString
		)
		if err := rows.Scan(&factID, &queryString, &eventType); err != nil {
			t.Fatal(err)
		}
		if eventType != "ask" {
			t.Errorf("row %d event_type = %q, want ask", len(seen), eventType)
		}
		if !queryString.Valid || queryString.String != "what did we ship" {
			t.Errorf("row %d query_string = %v, want \"what did we ship\"", len(seen), queryString)
		}
		seen = append(seen, factID)
	}
	if len(seen) != 3 || seen[0] != "f1" || seen[1] != "f2" || seen[2] != "f3" {
		t.Errorf("rows = %v, want [f1 f2 f3]", seen)
	}
}

// TestLogRetrievals_EmptyIsNoop confirms the read-path defer is safe
// to call when a query returned zero facts.
func TestLogRetrievals_EmptyIsNoop(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.LogRetrievals("recall", nil, "q", "alice", "claude"); err != nil {
		t.Fatalf("nil slice not a no-op: %v", err)
	}
	if err := s.LogRetrievals("recall", []string{}, "q", "alice", "claude"); err != nil {
		t.Fatalf("empty slice not a no-op: %v", err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM retrievals`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("expected zero rows, got %d", count)
	}
}

// TestLogRetrievals_EmptyQueryStringStoresNull confirms a blank
// queryString writes SQL NULL rather than the empty string, so
// analyses can distinguish "no query passed" from "user typed empty."
func TestLogRetrievals_EmptyQueryStringStoresNull(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.LogRetrieval("recall", "f1", "", "", ""); err != nil {
		t.Fatalf("LogRetrieval failed: %v", err)
	}

	var q sql.NullString
	if err := s.db.QueryRow(`SELECT query_string FROM retrievals`).Scan(&q); err != nil {
		t.Fatal(err)
	}
	if q.Valid {
		t.Errorf("expected NULL query_string, got %q", q.String)
	}
}
