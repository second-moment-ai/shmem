package mcpserver

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

func TestSessionUsageLine(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := t.TempDir()
	if got := sessionUsageLine(dir, "s1"); got != "" {
		t.Errorf("no store: %q", got)
	}
	st, err := store.Open(filepath.Join(dir, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if got := sessionUsageLine(dir, "s1"); got != "" {
		t.Errorf("empty usage log: %q", got)
	}
	d, err := usage.OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSaved})
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSkipped, SkipReason: "dedup"})
	_ = d.InsertRead(&usage.Read{ID: usage.NewReadID(), SessionID: "s1", NCited: 1}, usage.RowAt(usage.KindAsk, "succeeded", time.Now()))
	d.Close()
	// No verdict yet: no used count, rather than a 0 that reads as
	// "not used".
	want := "\n\nThis session: 1 saved, 0 skipped, 0 failed captures; 1 asks, 0 recalls"
	if got := sessionUsageLine(dir, "s1"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	raw, err := sql.Open(sqlitedrv.DriverName, "file:"+usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE activity_log SET uptake = 'not_taken' WHERE n_cited > 0`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	want = "\n\nThis session: 1 saved, 0 skipped, 0 failed captures; 1 asks (0 used), 0 recalls"
	if got := sessionUsageLine(dir, "s1"); got != want {
		t.Errorf("with a verdict: got %q, want %q", got, want)
	}
	if got := sessionUsageLine(dir, "other"); got != "" {
		t.Errorf("other session: %q", got)
	}
}

// The stats operation itself adds the session line, so every transport
// that knows the caller's session gets it, not only the MCP tool.
func TestStatsOperation_SessionLine(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_USAGE", "on")
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	if _, err := addMemory(newTestLLM(), "test fact", "user"); err != nil {
		t.Fatal(err)
	}
	dir := usageDir(RequestScope{})
	if dir == "" {
		t.Fatal("no usage dir for a local caller")
	}
	d, err := usage.OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSaved})
	d.Close()

	const line = "This session: 1 saved"
	res, err := opMemoriesStats.Run(context.Background(), ops.Caller{Session: "s1"}, memoriesStatsIn{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Result, line) {
		t.Errorf("stats for session s1 = %q, want the session line", res.Result)
	}
	res, err = opMemoriesStats.Run(context.Background(), ops.Caller{}, memoriesStatsIn{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Result, "This session") {
		t.Errorf("stats with no session = %q, want no session line", res.Result)
	}
}
