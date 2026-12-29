package mcpserver

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// TestRecallMemory_LogsRetrievals confirms that every fact returned by
// the MCP recall_memory tool gets a row in the retrievals table.
// Pairs with the activity_log expectation (which only records the call
// happened) — retrievals is the per-fact strict superset.
func TestRecallMemory_LogsRetrievals(t *testing.T) {
	closeCachesOnCleanup(t)
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "alice@host")
	t.Setenv("SHMEM_CALLER_AGENT", "claude-code")

	l := newTestLLM()

	if _, err := addMemory(l, "The cat sat on the mat", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := addMemory(l, "The dog played in the park", "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := addMemory(l, "Today's weather is sunny", "llm"); err != nil {
		t.Fatal(err)
	}

	if _, err := RecallMemory(l, RequestScope{}, "cat", 10, 0, 0, "", "", "alice@host", "claude-code"); err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}

	// FactStore's SQLite file lives at <tree>/facts/shmem.db. Open
	// directly with database/sql so we don't tangle with FactStore's
	// own lock during the assertion.
	dbPath := filepath.Join(tmp, "facts", "shmem.db")
	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var count int
	if err := d.QueryRow(
		`SELECT COUNT(*) FROM retrievals WHERE event_type='recall' AND query_string='cat'`,
	).Scan(&count); err != nil {
		t.Fatalf("count retrievals: %v", err)
	}
	if count == 0 {
		t.Fatalf("expected at least 1 retrievals row, got 0")
	}

	// Verify caller identity propagates.
	rows, err := d.Query(
		`SELECT caller_user, caller_agent FROM retrievals WHERE event_type='recall'`,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var cu, ca string
		if err := rows.Scan(&cu, &ca); err != nil {
			t.Fatal(err)
		}
		if cu != "alice@host" {
			t.Errorf("caller_user = %q, want alice@host", cu)
		}
		if ca != "claude-code" {
			t.Errorf("caller_agent = %q, want claude-code", ca)
		}
	}
}

// TestRecallMemory_NoFactsNoRetrievalsRows confirms that the
// retrievals table doesn't get spurious rows when a recall returned
// nothing.
func TestRecallMemory_NoFactsNoRetrievalsRows(t *testing.T) {
	closeCachesOnCleanup(t)
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	if _, err := RecallMemory(l, RequestScope{}, "anything", 10, 0, 0, "", "", "", ""); err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}

	dbPath := filepath.Join(tmp, "facts", "shmem.db")
	d, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var count int
	if err := d.QueryRow(`SELECT COUNT(*) FROM retrievals`).Scan(&count); err != nil {
		t.Fatalf("count retrievals: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 retrievals rows for empty recall, got %d", count)
	}
}
