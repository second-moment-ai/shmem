package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/agentnote"
	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

const (
	readFactA = "0b9f5f3e-1c2d-4e5f-8a9b-0c1d2e3f4a5b"
	readFactB = "7a6b5c4d-3e2f-4a1b-9c8d-7e6f5a4b3c2d"
)

// hookFactsByContent opens the hook test store and returns its facts keyed
// by the first line of their content.
func hookFactsByContent(t *testing.T, dbPath string) map[string]types.Fact {
	t.Helper()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	facts, err := st.FactsSince(time.Time{}, 1000, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]types.Fact{}
	for _, f := range facts {
		out[strings.SplitN(f.Content, "\n", 2)[0]] = f
	}
	return out
}

// findFact returns the fact whose content starts with prefix.
func findFact(t *testing.T, facts map[string]types.Fact, prefix string) types.Fact {
	t.Helper()
	for first, f := range facts {
		if strings.HasPrefix(first, prefix) {
			return f
		}
	}
	t.Fatalf("no fact starts with %q", prefix)
	return types.Fact{}
}

// Every path an agent reads memory by is stored, labelled as a read, with
// what the hook knows about it: the tool, the query, and the facts it
// returned. Other captures are not
// labelled.
func TestHookStoresReadsLabelled(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()

	// The session's prompt.
	if err := runHookCmd(t, newHookUserMessageCmd(), map[string]any{
		"prompt": "what did we decide about pagination?", "session_id": "s1", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}

	// A CLI read and an MCP recall the usage log recorded, which the hook
	// finds the returned facts of by tool-use id.
	now := time.Now()
	d, err := usage.OpenWriter(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		read usage.Read
		kind string
	}{
		{usage.Read{ID: "r_cli", Surface: usage.SurfaceCLI, SessionID: "s1", CLIJoinHash: usage.HashCLIJoin("pagination"), CwdHash: usage.HashCwd(cwd)}, usage.KindRecall},
		{usage.Read{ID: "r_mcp", Surface: usage.SurfaceMCP, SessionID: "s1", ToolUseID: "toolu_recall"}, usage.KindRecall},
	} {
		if err := d.InsertRead(&r.read, usage.RowAt(r.kind, "succeeded", now)); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	for id, facts := range map[string][]string{"r_cli": {readFactB, readFactA}, "r_mcp": {readFactA}} {
		if err := st.LogReadRetrievals("recall", facts, "pagination", "", "", &usage.Read{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	askAnswer := "[single-session, 2 facts, retrieval=3ms, synthesis=40ms]\n\nCursor pagination [1].\n\nSources\n  [1] pagination\n      " + readFactA
	askResp, _ := json.Marshal([]map[string]string{{"type": "text", "text": agentnote.Append(askAnswer, agentnote.TelemetryOffer)}})
	tool := func(name string, input map[string]any, response any, toolUseID string) {
		t.Helper()
		if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
			"tool_name": name, "tool_input": input, "tool_response": response,
			"tool_use_id": toolUseID, "session_id": "s1", "cwd": cwd,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tool("mcp__shmem__ask_memory", map[string]any{"question": "what did we decide about pagination?"}, json.RawMessage(askResp), "toolu_ask")
	tool("mcp__shmem__recall_memory", map[string]any{"query": "pagination cursor"}, "Found 1 memories:\n\n1. [2026-01-01 10:00] (user) cursor pagination", "toolu_recall")
	tool("Bash", map[string]any{"command": `shmem ask "why cursor pagination?"`}, map[string]any{"stdout": "Offsets drift under writes."}, "toolu_shell")
	tool("Bash", map[string]any{"command": "cd sub && shmem query pagination"}, map[string]any{"stdout": "[" + readFactB + "] (user) cursor pagination"}, "toolu_compound")
	tool("shmem_ask_memory", map[string]any{"question": "who owns the limiter?"}, "The platform team.", "call_opencode")
	tool("mcp__github__search_issues", map[string]any{"query": "pagination bug"}, "Found 3 issues about pagination", "toolu_other")
	tool("Bash", map[string]any{"command": "go test ./internal/store/..."}, map[string]any{"stdout": "ok  store 0.2s"}, "toolu_go")
	if err := runHookCmd(t, newHookUserMessageCmd(), map[string]any{
		"prompt": "shmem ask what is the deploy window?", "session_id": "s1", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}

	facts := hookFactsByContent(t, dbPath)
	prompt := findFact(t, facts, "what did we decide about pagination?")
	if readfact.IsRead(prompt.Metadata) {
		t.Errorf("an ordinary prompt is labelled a read: %v", prompt.Metadata)
	}

	for _, c := range []struct {
		name, prefix          string
		tool, query, returned string
	}{
		{"MCP ask_memory", "[mcp__shmem__ask_memory]", "ask_memory", "what did we decide about pagination?", readFactA},
		{"MCP recall_memory", "[mcp__shmem__recall_memory]", "recall_memory", "pagination cursor", readFactA},
		{"shell shmem ask", "[Bash] shmem ask", "shmem ask", "why cursor pagination?", ""},
		{"compound shell line", "[Bash] cd sub && shmem query", "shmem query", "pagination", readFactB + "," + readFactA},
		{"OpenCode MCP name", "[shmem_ask_memory]", "ask_memory", "who owns the limiter?", ""},
	} {
		f := findFact(t, facts, c.prefix)
		m := f.Metadata
		if !readfact.IsRead(m) {
			t.Errorf("%s: not labelled a read: %v", c.name, m)
			continue
		}
		for k, want := range map[string]string{
			readfact.KeyTool: c.tool, readfact.KeyQuery: c.query, readfact.KeyReturned: c.returned,
		} {
			if m[k] != want {
				t.Errorf("%s: %s = %q, want %q", c.name, k, m[k], want)
			}
		}
	}

	ask := findFact(t, facts, "[mcp__shmem__ask_memory]")
	if !strings.HasSuffix(ask.Content, readFactA) {
		t.Errorf("ask_memory's agent notes were stored: %q", ask.Content)
	}

	// A prompt that is a read is labelled.
	p := findFact(t, facts, "shmem ask what is the deploy window?")
	if !readfact.IsRead(p.Metadata) {
		t.Errorf("read prompt metadata = %v", p.Metadata)
	}

	for _, prefix := range []string{"[mcp__github__search_issues]", "[Bash] go test"} {
		m := findFact(t, facts, prefix).Metadata
		for _, k := range []string{readfact.Key, readfact.KeyTool, readfact.KeyQuery, readfact.KeyReturned} {
			if _, ok := m[k]; ok {
				t.Errorf("%s: non-read carries %s: %v", prefix, k, m)
			}
		}
	}

	// The shell read's hook run is a save now, not a skip.
	ud, err := usage.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ud.Close()
	runs, _ := ud.RecentHookRuns(20)
	for _, r := range runs {
		if r.ToolUseID == "toolu_shell" && r.Outcome != usage.HookSaved {
			t.Errorf("shell read hook run = %+v, want saved", r)
		}
	}
}

// SHMEM_INCOGNITO still stores nothing, reads included.
func TestHookIncognitoSkipsReads(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_INCOGNITO", "1")
	cwd := t.TempDir()
	for _, in := range []map[string]any{
		{"tool_name": "mcp__shmem__ask_memory", "tool_input": map[string]any{"question": "what broke the limiter?"}, "tool_response": "The deploy reset it.", "tool_use_id": "toolu_i1"},
		{"tool_name": "Bash", "tool_input": map[string]any{"command": "shmem query limiter"}, "tool_response": map[string]any{"stdout": "limiter facts"}, "tool_use_id": "toolu_i2"},
	} {
		in["session_id"], in["cwd"] = "s1", cwd
		if err := runHookCmd(t, newHookToolUseCmd(), in); err != nil {
			t.Fatal(err)
		}
	}
	if facts := hookFactsByContent(t, dbPath); len(facts) != 0 {
		t.Errorf("incognito stored %d facts", len(facts))
	}
}

// A read's query passes the project's .shmemignore rules like its content.
func TestHookReadQueryFollowsShmemignore(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(os.Getenv("SHMEM_ROOT"), ".shmemignore"), []byte("hunter2-[a-z]+\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
		"tool_name": "mcp__shmem__recall_memory", "tool_input": map[string]any{"query": "password hunter2-stage"},
		"tool_response": "Found 0 memories:", "tool_use_id": "toolu_r", "session_id": "s1", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}
	f := findFact(t, hookFactsByContent(t, dbPath), "[mcp__shmem__recall_memory]")
	if q := f.Metadata[readfact.KeyQuery]; q != "password " {
		t.Errorf("shmem_read_query = %q, want the redacted query", q)
	}
	if strings.Contains(f.Content, "hunter2") {
		t.Errorf("content not redacted: %q", f.Content)
	}
}

// A Claude Code read links to the prompt it served through the message
// tree: its parent_fact_id is the prompt's fact.
func TestHookReadLinksToPromptByTree(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	prompt := "what did we decide about pagination?"
	writeTreeTranscript(t, tp,
		tUser("u1", "", prompt),
		tAssistant("a1", "u1", map[string]any{"type": "tool_use", "id": "toolu_ask", "name": "mcp__shmem__ask_memory",
			"input": map[string]any{"question": prompt}}),
		tResult("r1", "a1", "toolu_ask", "Cursor pagination."),
	)
	if err := runHookCmd(t, newHookUserMessageCmd(), map[string]any{
		"prompt": prompt, "session_id": "S", "cwd": cwd, "transcript_path": tp,
	}); err != nil {
		t.Fatal(err)
	}
	if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
		"tool_name": "mcp__shmem__ask_memory", "tool_input": map[string]any{"question": prompt},
		"tool_response": "Cursor pagination, decided in the API review.", "tool_use_id": "toolu_ask",
		"session_id": "S", "cwd": cwd, "transcript_path": tp,
	}); err != nil {
		t.Fatal(err)
	}

	facts := hookFactsByContent(t, dbPath)
	p := findFact(t, facts, prompt)
	r := findFact(t, facts, "[mcp__shmem__ask_memory]")
	if !readfact.IsRead(r.Metadata) {
		t.Fatalf("read not labelled: %v", r.Metadata)
	}
	if got := r.Metadata[types.MetaParentFactID]; got != string(p.ID) {
		t.Errorf("read parent_fact_id = %q, want the prompt %q", got, p.ID)
	}
	if got := r.Metadata[types.MetaToolUseID]; got != "toolu_ask" {
		t.Errorf("read tool_use_id = %q, want toolu_ask", got)
	}
}
