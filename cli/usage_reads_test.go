package cli

import (
	"database/sql"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// cliLogCount runs a count against the active store's shmem.db.
func cliLogCount(t *testing.T, q string, args ...any) int {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+usage.Path(projects.GetActiveDBPath())+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// `shmem query` writes one activity_log row per run, as it always has:
// with usage recording on it carries the read's usage columns, and the
// retrievals rows carry its id and each fact's rank; with it off both
// are the plain rows of before.
func TestQueryLogsOneReadRow(t *testing.T) {
	installSandbox(t)
	for _, k := range []string{"SHMEM_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_USAGE", "on")
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"the burst clamp broke on deploy", "the burst clamp limiter resets"} {
		if _, err := memDB.Insert(c, types.SourceUser, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	query := func() {
		t.Helper()
		_ = captureStdout(t, func() {
			cmd := newQueryCmd()
			cmd.SetArgs([]string{"burst", "clamp"})
			if err := cmd.Execute(); err != nil {
				t.Errorf("query: %v", err)
			}
		})
	}
	query()
	if n := cliLogCount(t, `SELECT count(*) FROM activity_log WHERE event_type = 'recall'`); n != 1 {
		t.Fatalf("recall rows = %d, want 1", n)
	}
	var readID string
	raw, _ := sql.Open("sqlite", "file:"+usage.Path(projects.GetActiveDBPath())+"?mode=ro")
	err = raw.QueryRow(`SELECT read_id FROM activity_log WHERE event_type = 'recall' AND surface = 'cli'
		AND status = 'succeeded' AND cli_join_hash = ? AND n_retrieved = 2 AND total_ms IS NOT NULL`,
		usage.HashCLIJoin("burst clamp")).Scan(&readID)
	raw.Close()
	if err != nil {
		t.Fatalf("the recall row lacks its usage columns: %v", err)
	}
	if n := cliLogCount(t, `SELECT count(*) FROM retrievals WHERE read_id = ? AND rank IN (1, 2) AND cited = 0
		AND query_string = 'burst clamp'`, readID); n != 2 {
		t.Errorf("retrievals rows with the read's id = %d, want 2", n)
	}

	t.Setenv("SHMEM_USAGE", "off")
	query()
	if n := cliLogCount(t, `SELECT count(*) FROM activity_log WHERE event_type = 'recall'`); n != 2 {
		t.Errorf("recall rows after a second run = %d, want 2", n)
	}
	if n := cliLogCount(t, `SELECT count(*) FROM activity_log WHERE event_type = 'recall' AND read_id IS NULL AND surface = ''`); n != 1 {
		t.Errorf("plain recall rows with usage off = %d, want 1", n)
	}
	if n := cliLogCount(t, `SELECT count(*) FROM retrievals WHERE read_id IS NULL AND rank IS NULL`); n != 2 {
		t.Errorf("plain retrievals rows with usage off = %d, want 2", n)
	}
}
