package cli

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// The capture hook labels a Bash call a read when it claims a CLI read
// the usage log recorded for it, or when its command parses as one (the
// rule is readfact's package comment). These tests run the PostToolUse
// hook against a store whose usage log holds the reads a `shmem ask` or
// `shmem query` would have written.

// recordCLIRead writes what a `shmem ask` (kind usage.KindAsk) or
// `shmem query` (usage.KindRecall) run in session, with question,
// records in the usage log: its activity_log row, unclaimed, and a
// retrievals row per fact it returned.
func recordCLIRead(t *testing.T, dbPath, id, kind, session, question string, facts ...string) {
	t.Helper()
	d, err := usage.OpenWriter(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	r := usage.Read{ID: id, Surface: usage.SurfaceCLI, SessionID: session, SessionSource: usage.SessionEnv,
		CLIJoinHash: usage.HashCLIJoin(question)}
	if err := d.InsertRead(&r, usage.RowAt(kind, "succeeded", time.Now())); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if len(facts) == 0 {
		return
	}
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.LogReadRetrievals(kind, facts, question, "", "", &usage.Read{ID: id}); err != nil {
		t.Fatal(err)
	}
}

// bashHook runs the PostToolUse hook for a Bash call in session S.
func bashHook(t *testing.T, cwd, toolUseID, command, stdout string) {
	t.Helper()
	if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
		"tool_name": "Bash", "tool_input": map[string]any{"command": command},
		"tool_response": map[string]any{"stdout": stdout},
		"tool_use_id":   toolUseID, "session_id": "S", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}
}

// promptHook runs the UserPromptSubmit hook in session S, as Claude Code
// does before the turn's first tool call; a call whose command names no
// read claims only a read that started after the session's previous hook
// run. It sleeps a little after, so a read recorded next starts later.
func promptHook(t *testing.T, cwd string) {
	t.Helper()
	if err := runHookCmd(t, newHookUserMessageCmd(), map[string]any{
		"prompt": "check the deploy notes please", "session_id": "S", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
}

// shellReadOf returns the hook_runs.shell_read of the run for toolUseID.
func shellReadOf(t *testing.T, dbPath, toolUseID string) string {
	t.Helper()
	d, err := usage.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	runs, err := d.RecentHookRuns(50)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.ToolUseID == toolUseID {
			return r.ShellRead
		}
	}
	t.Fatalf("no hook run for %s", toolUseID)
	return ""
}

// wantRead checks that the fact starting with prefix is labelled a read
// with these read keys.
func wantRead(t *testing.T, dbPath, prefix, tool, query, returned string) {
	t.Helper()
	m := findFact(t, hookFactsByContent(t, dbPath), prefix).Metadata
	if !readfact.IsRead(m) {
		t.Errorf("%s: not labelled a read: %v", prefix, m)
		return
	}
	for k, want := range map[string]string{readfact.KeyTool: tool, readfact.KeyQuery: query, readfact.KeyReturned: returned} {
		if m[k] != want {
			t.Errorf("%s: %s = %q, want %q", prefix, k, m[k], want)
		}
	}
}

// wantNotRead checks that the fact starting with prefix carries no read
// label or read keys.
func wantNotRead(t *testing.T, dbPath, prefix string) {
	t.Helper()
	m := findFact(t, hookFactsByContent(t, dbPath), prefix).Metadata
	for _, k := range []string{readfact.Key, readfact.KeyTool, readfact.KeyQuery, readfact.KeyReturned} {
		if _, ok := m[k]; ok {
			t.Errorf("%s: carries %s: %v", prefix, k, m)
		}
	}
}

// A read a script runs is invisible in the command; the hook claims its
// usage-log row and labels the capture with the read's own tool, question
// and returned facts.
func TestHookShellRead_Script(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	promptHook(t, cwd)
	recordCLIRead(t, dbPath, "r_script", usage.KindAsk, "S", "what is the deploy window?", readFactA)
	bashHook(t, cwd, "toolu_script", "./ask.sh", "Tuesdays after the freeze lifts.")
	wantRead(t, dbPath, "[Bash] ./ask.sh", "shmem ask", "what is the deploy window?", readFactA)
	if got := shellReadOf(t, dbPath, "toolu_script"); got != usage.ShellReadClaimed {
		t.Errorf("shell_read = %q, want %q", got, usage.ShellReadClaimed)
	}
}

// The parser reads only a command's first line; a read on the second is
// claimed by its question's hash.
func TestHookShellRead_SecondLine(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	recordCLIRead(t, dbPath, "r_line2", usage.KindRecall, "S", "burst clamp", readFactB, readFactA)
	bashHook(t, cwd, "toolu_multi", "cd /home/user/app\nshmem query burst clamp", "two facts")
	wantRead(t, dbPath, "[Bash] cd /home/user/app", "shmem query", "burst clamp", readFactB+","+readFactA)
	if got := shellReadOf(t, dbPath, "toolu_multi"); got != usage.ShellReadClaimed {
		t.Errorf("shell_read = %q, want %q", got, usage.ShellReadClaimed)
	}
}

// Two calls in one session, each with its own read waiting: each claims
// its own by the question's hash, whichever hook runs first.
func TestHookShellRead_TwoCallsByHash(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	recordCLIRead(t, dbPath, "r_one", usage.KindAsk, "S", "who owns the limiter?", readFactA)
	recordCLIRead(t, dbPath, "r_two", usage.KindAsk, "S", "why cursor pagination?", readFactB)
	bashHook(t, cwd, "toolu_two", `shmem ask "why cursor pagination?"`, "Offsets drift under writes.")
	bashHook(t, cwd, "toolu_one", `shmem ask "who owns the limiter?"`, "The platform team.")
	wantRead(t, dbPath, `[Bash] shmem ask "who owns`, "shmem ask", "who owns the limiter?", readFactA)
	wantRead(t, dbPath, `[Bash] shmem ask "why cursor`, "shmem ask", "why cursor pagination?", readFactB)
	for _, id := range []string{"toolu_one", "toolu_two"} {
		if got := shellReadOf(t, dbPath, id); got != usage.ShellReadBoth {
			t.Errorf("%s shell_read = %q, want %q", id, got, usage.ShellReadBoth)
		}
	}
}

// With usage recording off there is no row to claim; the parser still
// labels a plain read, with the question from the command.
func TestHookShellRead_UsageOffParser(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_USAGE", "off")
	bashHook(t, t.TempDir(), "toolu_off", `shmem ask "what is the deploy window?"`, "Tuesdays.")
	wantRead(t, dbPath, "[Bash] shmem ask", "shmem ask", "what is the deploy window?", "")
}

// A command that only mentions a read, with no row to claim, is not one.
func TestHookShellRead_MentionIsNotRead(t *testing.T) {
	dbPath := usageHookEnv(t)
	bashHook(t, t.TempDir(), "toolu_grep", `grep -rn "shmem ask" docs`, "docs/cli.md:12: shmem ask")
	wantNotRead(t, dbPath, "[Bash] grep")
	if got := shellReadOf(t, dbPath, "toolu_grep"); got != usage.ShellReadNeither {
		t.Errorf("shell_read = %q, want %q", got, usage.ShellReadNeither)
	}
}

// The known risk, pinned down: two calls run at once, the read is made by
// the one whose command does not show it, and the other call's hook runs
// first. A call whose command names no read takes the lone unclaimed read
// in its session, so the first hook takes it, and the call that made it
// is left unlabelled (its command text does not parse as a read either).
// The hash cannot help when neither command names the read.
func TestHookShellRead_ParallelCallTakesOthersRead(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	promptHook(t, cwd)
	recordCLIRead(t, dbPath, "r_par", usage.KindAsk, "S", "what is the deploy window?", readFactA)
	bashHook(t, cwd, "toolu_ls", "ls -la src", "total 0")
	bashHook(t, cwd, "toolu_script", "./ask.sh", "Tuesdays after the freeze lifts.")
	wantRead(t, dbPath, "[Bash] ls -la src", "shmem ask", "what is the deploy window?", readFactA)
	wantNotRead(t, dbPath, "[Bash] ./ask.sh")
	if got := shellReadOf(t, dbPath, "toolu_ls"); got != usage.ShellReadClaimed {
		t.Errorf("ls shell_read = %q, want %q", got, usage.ShellReadClaimed)
	}
}

// With shmem's hooks at both user and project level, Claude Code runs
// two PostToolUse hooks for one call, and the one that claims the read
// may not be the one picked to save the capture. The read is already
// joined to the call when the saving hook runs; it is still labelled.
func TestHookShellRead_SiblingClaimed(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	promptHook(t, cwd)
	recordCLIRead(t, dbPath, "r_sib", usage.KindAsk, "S", "what is the deploy window?", readFactA)
	// The sibling hook claims the read first.
	if got := usage.ClaimCLIReads(dbPath, "toolu_script", "S", usage.HashCwd(cwd), []string{""}, true); len(got) != 1 {
		t.Fatalf("sibling claimed %+v, want r_sib", got)
	}
	bashHook(t, cwd, "toolu_script", "./ask.sh", "Tuesdays after the freeze lifts.")
	wantRead(t, dbPath, "[Bash] ./ask.sh", "shmem ask", "what is the deploy window?", readFactA)
}

// A read left unclaimed from before the session's previous hook (a call
// no hook saw, a shell outside the agent) is not taken by a later call
// whose command names no read.
func TestHookShellRead_StaleReadNotTaken(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	recordCLIRead(t, dbPath, "r_stale", usage.KindAsk, "S", "what is the deploy window?", readFactA)
	time.Sleep(2 * time.Millisecond)
	if err := runHookCmd(t, newHookUserMessageCmd(), map[string]any{
		"prompt": "run the tests please", "session_id": "S", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	bashHook(t, cwd, "toolu_go", "go test ./...", "ok  store 0.2s")
	wantNotRead(t, dbPath, "[Bash] go test")
	if got := shellReadOf(t, dbPath, "toolu_go"); got != usage.ShellReadNeither {
		t.Errorf("shell_read = %q, want %q", got, usage.ShellReadNeither)
	}
}

// A command the parser cannot follow (a heredoc with an odd apostrophe)
// names no read, and takes a read left over from before the session's
// previous hook no more than any other such command does.
func TestHookShellRead_UntokenizableNotTakingStale(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	recordCLIRead(t, dbPath, "r_stale", usage.KindAsk, "S", "what is the deploy window?", readFactA)
	time.Sleep(2 * time.Millisecond)
	if err := runHookCmd(t, newHookUserMessageCmd(), map[string]any{
		"prompt": "write the notes file", "session_id": "S", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	bashHook(t, cwd, "toolu_heredoc", "cat > notes.txt <<EOF\nit's done\nEOF", "")
	wantNotRead(t, dbPath, "[Bash] cat > notes.txt")
	if got := shellReadOf(t, dbPath, "toolu_heredoc"); got != usage.ShellReadNeither {
		t.Errorf("shell_read = %q, want %q", got, usage.ShellReadNeither)
	}
}

// Only Claude Code's Bash claims reads; other shell tools are labelled by
// the parser alone, and their runs, like an MCP read's, record no
// shell_read.
func TestHookShellRead_OtherToolsParserOnly(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	recordCLIRead(t, dbPath, "r_other", usage.KindAsk, "S", "what is the deploy window?", readFactA)
	for _, c := range []struct {
		tool, id string
		input    map[string]any
	}{
		{"run_terminal_cmd", "toolu_cursor", map[string]any{"command": "./ask.sh"}},
		{"mcp__shmem__ask_memory", "toolu_mcp", map[string]any{"question": "who owns the limiter?"}},
	} {
		if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
			"tool_name": c.tool, "tool_input": c.input, "tool_response": "The platform team, since the reorg.",
			"tool_use_id": c.id, "session_id": "S", "cwd": cwd,
		}); err != nil {
			t.Fatal(err)
		}
		if got := shellReadOf(t, dbPath, c.id); got != "" {
			t.Errorf("%s shell_read = %q, want empty", c.tool, got)
		}
	}
	wantNotRead(t, dbPath, "[run_terminal_cmd]")
	wantRead(t, dbPath, "[mcp__shmem__ask_memory]", "ask_memory", "who owns the limiter?", "")
}
