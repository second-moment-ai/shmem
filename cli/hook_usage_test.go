package cli

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

func usageHookEnv(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "db")
	t.Setenv("SHMEM_USAGE", "on")
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_DB_PATH", dbPath)
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv("SHMEM_INCOGNITO", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)
	// The usage log lives in the store; a hook that saves nothing writes
	// to it directly and never creates it, so the store exists first, as
	// it does on any machine that has captured before.
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	return dbPath
}

func runHookCmd(t *testing.T, cmd *cobra.Command, payload map[string]any) error {
	t.Helper()
	in, _ := json.Marshal(payload)
	restore := withStdin(t, string(in))
	defer restore()
	cmd.SetArgs(nil)
	return cmd.Execute()
}

// The PostToolUse hook for a shmem read tool attributes the read the MCP
// server recorded under that tool-use id to the hook's session, records
// its own run as saved with the fact id, and upserts the session.
func TestHookToolUseJoinsReadAndRecordsRun(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()

	// What an MCP recall_memory left behind, with the spawn-time id.
	d, err := usage.OpenWriter(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.InsertRead(&usage.Read{ID: "r_test0001", Surface: usage.SurfaceMCP,
		SessionID: "spawn-id", ToolUseID: "toolu_join_1"}, usage.RowAt(usage.KindRecall, "succeeded", time.Now())); err != nil {
		t.Fatal(err)
	}
	d.Close()

	err = runHookCmd(t, newHookToolUseCmd(), map[string]any{
		"tool_name":     "mcp__shmem__recall_memory",
		"tool_input":    map[string]any{"query": "burst clamp"},
		"tool_response": "Found 1 memories: the burst clamp broke because the limiter reset on deploy.",
		"tool_use_id":   "toolu_join_1",
		"session_id":    "current-id",
		"cwd":           cwd,
	})
	if err != nil {
		t.Fatal(err)
	}

	d, err = usage.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	reads, _ := d.RecentReads(1)
	if reads[0].SessionID != "current-id" || reads[0].SessionSource != usage.SessionToolUseJoin {
		t.Errorf("read not joined: %q/%q", reads[0].SessionID, reads[0].SessionSource)
	}
	runs, _ := d.RecentHookRuns(5)
	if len(runs) != 1 {
		t.Fatalf("hook runs = %d, want 1", len(runs))
	}
	r := runs[0]
	if r.Event != "PostToolUse" || r.Outcome != usage.HookSaved || r.FactID == "" || r.SessionID != "current-id" || r.ToolUseID != "toolu_join_1" {
		t.Errorf("hook run = %+v", r)
	}
	s, _ := d.Summary(usage.Filter{SessionID: "current-id"})
	if s.Saved != 1 || s.Recalls != 1 {
		t.Errorf("summary = %+v", s)
	}
}

// Every deliberate no-save branch records a skipped run with its reason.
func TestHookRunsRecordSkipReasons(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()

	cases := []struct {
		name   string
		cmd    func() *cobra.Command
		in     map[string]any
		env    map[string]string
		reason string
	}{
		{"slash", newHookUserMessageCmd, map[string]any{"prompt": "/clear", "session_id": "s1", "cwd": cwd}, nil, "slash_command"},
		{"empty", newHookUserMessageCmd, map[string]any{"prompt": "  ", "session_id": "s1", "cwd": cwd}, nil, "empty"},
		{"injected", newHookUserMessageCmd, map[string]any{"prompt": "<system-reminder>x</system-reminder>", "session_id": "s1", "cwd": cwd}, nil, "injected"},
		{"short reply", newHookResponseCmd, map[string]any{"last_assistant_message": "ok", "session_id": "s1", "cwd": cwd}, nil, "short"},
		{"incognito", newHookUserMessageCmd, map[string]any{"prompt": "remember the plan", "session_id": "s1", "cwd": cwd}, map[string]string{"SHMEM_INCOGNITO": "1"}, "incognito"},
		{"shmem query", newHookToolUseCmd, map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "shmem ask \"what did we decide about pagination?\""}, "tool_response": map[string]any{"stdout": "Cursor pagination."}, "tool_use_id": "toolu_q", "session_id": "s1", "cwd": cwd}, nil, "shmem_query"},
		{"shmem query by path", newHookToolUseCmd, map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "/usr/local/bin/shmem query \"pagination\""}, "tool_response": map[string]any{"stdout": "Cursor pagination."}, "tool_use_id": "toolu_qp", "session_id": "s1", "cwd": cwd}, nil, "shmem_query"},
	}
	for _, c := range cases {
		for k, v := range c.env {
			t.Setenv(k, v)
		}
		if err := runHookCmd(t, c.cmd(), c.in); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		for k := range c.env {
			t.Setenv(k, "")
		}
		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		runs, _ := d.RecentHookRuns(1)
		d.Close()
		if len(runs) == 0 || runs[0].Outcome != usage.HookSkipped || runs[0].SkipReason != c.reason {
			t.Errorf("%s: run = %+v, want skipped/%s", c.name, runs, c.reason)
		}
	}
}

// A hook's row written with its first saved fact is finished when the
// hook returns: with the whole hook's duration, and as failed when the
// hook went on to fail after that save.
func TestHookRunFinishUpdatesSavedRow(t *testing.T) {
	for _, fail := range []bool{false, true} {
		dbPath := usageHookEnv(t)
		st, err := store.Open(filepath.Join(dbPath, "facts"))
		if err != nil {
			t.Fatal(err)
		}
		run := startHookRun(&cobra.Command{}, "Stop")
		run.payload("s-finish", "", t.TempDir())
		fact := types.Fact{ID: types.NewFactID(), Content: "the limiter resets on deploy", Source: types.SourceUser, Timestamp: time.Now()}
		logged, err := st.AddWithLog(fact, savedLog(string(fact.ID)))
		st.Close()
		if err != nil || !logged {
			t.Fatalf("AddWithLog: logged %v, %v", logged, err)
		}
		hookSaved(string(fact.ID))
		hookLogged()
		time.Sleep(30 * time.Millisecond) // the hook's work after its save
		var hookErr error
		if fail {
			hookErr = errors.New("save memory db: disk full")
		}
		run.finish(hookErr)

		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		runs, _ := d.RecentHookRuns(5)
		d.Close()
		if len(runs) != 1 {
			t.Fatalf("fail=%v: hook runs = %d, want 1", fail, len(runs))
		}
		r := runs[0]
		want := usage.HookSaved
		if fail {
			want = usage.HookFailed
		}
		if r.Outcome != want || r.FactID != string(fact.ID) {
			t.Errorf("fail=%v: run = %+v, want %s with the fact", fail, r, want)
		}
		if r.DurationMs < 30 {
			t.Errorf("fail=%v: duration %d ms, want the whole hook's (>= 30)", fail, r.DurationMs)
		}
	}
}
