package cli

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A session in the shape Copilot CLI 1.0.129 writes to
// ~/.copilot/session-state/<id>/events.jsonl: two turns, the second with a
// sub-agent, a tool call, and a message sent while the agent was working.
const (
	copilotTurnOne = `{"type":"session.start","data":{"sessionId":"s1"},"timestamp":"2026-01-05T10:00:00.000Z"}
{"type":"user.message","data":{"content":"List the files.","delivery":"idle"},"timestamp":"2026-01-05T10:00:01.000Z"}
{"type":"assistant.message","data":{"messageId":"m1","content":"","toolRequests":[{"name":"bash"}]},"timestamp":"2026-01-05T10:00:02.000Z"}
{"type":"assistant.message","data":{"messageId":"m2","content":"There is one file, a.txt."},"timestamp":"2026-01-05T10:00:03.000Z"}
{"type":"hook.start","data":{"hookInvocationId":"h1","hookType":"agentStop","input":{"sessionId":"s1","timestamp":1767607203100}},"timestamp":"2026-01-05T10:00:03.100Z"}
`
	copilotTurnTwo = `{"type":"user.message","data":{"content":"Use Postgres for the cache.","delivery":"idle"},"timestamp":"2026-01-05T10:01:00.000Z"}
{"type":"assistant.message","data":{"messageId":"m3","content":"I'll ask a helper to check the schema."},"timestamp":"2026-01-05T10:01:01.000Z"}
{"type":"user.message","agentId":"sub","data":{"content":"Check the schema.","delivery":"idle","source":"agent-s1"},"timestamp":"2026-01-05T10:01:02.000Z"}
{"type":"assistant.message","agentId":"sub","data":{"messageId":"m4","content":"The helper's own report."},"timestamp":"2026-01-05T10:01:03.000Z"}
{"type":"hook.start","agentId":"sub","data":{"hookInvocationId":"h2","hookType":"agentStop","input":{"sessionId":"sub","timestamp":1767607263100}},"timestamp":"2026-01-05T10:01:03.100Z"}
{"type":"user.message","data":{"content":"And keep the old table.","delivery":"steering"},"timestamp":"2026-01-05T10:01:04.000Z"}
{"type":"assistant.message","checkpoint":true,"data":{"messageId":"m2","content":"There is one file, a.txt."},"timestamp":"2026-01-05T10:01:05.000Z"}
{"type":"assistant.message","data":{"messageId":"m5","content":"Switched the cache to Postgres and kept the old table."},"timestamp":"2026-01-05T10:01:06.000Z"}
{"type":"hook.start","data":{"hookInvocationId":"h3","hookType":"agentStop","input":{"sessionId":"s1","timestamp":1767607266100}},"timestamp":"2026-01-05T10:01:06.100Z"}
`
	copilotStopOne = "2026-01-05T10:00:03.100Z"
	copilotStopTwo = "2026-01-05T10:01:06.100Z"

	copilotReplyOne = "There is one file, a.txt."
	copilotReplyTwo = "I'll ask a helper to check the schema.\n\nSwitched the cache to Postgres and kept the old table."
)

func TestReadCopilotReply(t *testing.T) {
	for _, c := range []struct{ name, transcript, stop, want string }{
		{"first turn", copilotTurnOne, copilotStopOne, copilotReplyOne},
		{"a later turn, without the sub-agent's words", copilotTurnOne + copilotTurnTwo, copilotStopTwo, copilotReplyTwo},
		{"events after the Stop are not its reply", copilotTurnOne + copilotTurnTwo, copilotStopOne, copilotReplyOne},
		{"a line that isn't JSON", "not json\n" + copilotTurnOne, copilotStopOne, copilotReplyOne},
		{"a sub-agent marked only by the call that started it", strings.ReplaceAll(copilotTurnTwo, `"agentId":"sub","data":{`, `"data":{"parentToolCallId":"c1",`), copilotStopTwo, copilotReplyTwo},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			if err := os.WriteFile(path, []byte(c.transcript), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := readCopilotReply(path, c.stop, time.Minute); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// Copilot CLI starts the Stop hook before the transcript holds the turn: the
// file can be missing, or end at the turn before, whose reply must not be
// taken for this one's. Lines can also arrive in pieces.
func TestReadCopilotReply_WaitsForTheTurn(t *testing.T) {
	for name, before := range map[string]string{"no file yet": "", "ends at the turn before": copilotTurnOne} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			late, stop, want := copilotTurnOne, copilotStopOne, copilotReplyOne
			if before != "" {
				late, stop, want = copilotTurnTwo, copilotStopTwo, copilotReplyTwo
				if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() {
				time.Sleep(60 * time.Millisecond)
				f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					done <- err
					return
				}
				defer f.Close()
				_, _ = f.WriteString(late[:len(late)/2])
				time.Sleep(60 * time.Millisecond)
				_, err = f.WriteString(late[len(late)/2:])
				done <- err
			}()
			got := readCopilotReply(path, stop, time.Minute)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

// Without a record of the Stop, the reply is still found once the wait ends.
func TestReadCopilotReply_NoStopRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	var kept []string
	for _, l := range strings.SplitAfter(copilotTurnOne+copilotTurnTwo, "\n") {
		if !strings.Contains(l, "hook.start") {
			kept = append(kept, l)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(kept, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readCopilotReply(path, copilotStopTwo, 50*time.Millisecond); got != copilotReplyTwo {
		t.Errorf("got %q, want %q", got, copilotReplyTwo)
	}
	if got := readCopilotReply(filepath.Join(t.TempDir(), "missing"), copilotStopTwo, 50*time.Millisecond); got != "" {
		t.Errorf("a missing transcript gave %q", got)
	}
}

func copilotHookSandbox(t *testing.T) (store string) {
	t.Helper()
	store = filepath.Join(t.TempDir(), "store")
	t.Setenv("SHMEM_DB_PATH", store)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("SHMEM_INCOGNITO", "")
	t.Setenv("SHMEM_SCAN", "off")
	return store
}

// runCopilotHook runs the hook on a raw payload and returns every fact in the
// store.
func runCopilotHook(t *testing.T, store, payload string) []types.Fact {
	t.Helper()
	stdin := os.Stdin
	r, w, _ := os.Pipe()
	_, _ = io.WriteString(w, payload)
	w.Close()
	os.Stdin = r
	defer func() { os.Stdin = stdin }()

	cmd := newHookCopilotCmd()
	cmd.Flags().String("caller-agent", "copilot-cli", "")
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("hook: %v", err)
	}
	memDB, err := db.Open(store, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestHookCopilot_SavesATurn(t *testing.T) {
	store := copilotHookSandbox(t)
	transcript := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(transcript, []byte(copilotTurnOne), 0o600); err != nil {
		t.Fatal(err)
	}
	runCopilotHook(t, store, `{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":"/w","prompt":"List the files."}`)
	runCopilotHook(t, store, `{"hook_event_name":"PostToolUse","session_id":"s1","cwd":"/w","tool_use_id":"c1","tool_name":"Bash","tool_input":{"command":"ls -1 /w"},"tool_result":{"result_type":"success","text_result_for_llm":"a.txt\n<shellId: 0 completed with exit code 0>"}}`)
	facts := runCopilotHook(t, store, `{"hook_event_name":"Stop","session_id":"s1","cwd":"/w","timestamp":"`+copilotStopOne+`","transcript_path":"`+transcript+`"}`)

	want := map[types.Source]string{
		types.SourceUser: "List the files.",
		types.SourceTool: "[Bash] ls -1 /w\na.txt",
		types.SourceLLM:  copilotReplyOne,
	}
	if len(facts) != len(want) {
		t.Fatalf("got %d facts, want %d: %q", len(facts), len(want), contents(facts))
	}
	for _, f := range facts {
		if f.Content != want[f.Source] {
			t.Errorf("%s fact = %q, want %q", f.Source, f.Content, want[f.Source])
		}
		if f.Metadata["caller_agent"] != "copilot-cli" || f.Metadata["session_id"] != "s1" {
			t.Errorf("%s fact is labelled %q in session %q", f.Source, f.Metadata["caller_agent"], f.Metadata["session_id"])
		}
	}
}

// Copilot CLI fires prompt and Stop hooks for sub-agents too. Their prompts
// are the main agent's words, never the user's.
func TestHookCopilot_SubagentTurnsAreNotTheUsers(t *testing.T) {
	store := copilotHookSandbox(t)
	runCopilotHook(t, store, `{"hook_event_name":"UserPromptSubmit","session_id":"sub","agent_id":"sub","cwd":"/w","prompt":"Check the schema and report back."}`)
	facts := runCopilotHook(t, store, `{"hook_event_name":"Stop","session_id":"sub","agent_id":"sub","cwd":"/w","timestamp":"`+copilotStopOne+`"}`)
	if len(facts) != 0 {
		t.Errorf("a sub-agent's turn was saved: %q", contents(facts))
	}
}

func TestHookCopilot_ToolCalls(t *testing.T) {
	for _, c := range []struct{ name, tool, input, output, want string }{
		{"a file is named by path", "Edit", `{"path":"/w/a.txt","old_str":"x","new_str":"y"}`, "File /w/a.txt updated with changes.", "[Edit] /w/a.txt\nFile /w/a.txt updated with changes."},
		{"a patch names its files", "Edit", `"*** Begin Patch\n*** Update File: a.txt\n+x\n*** Add File: docs/b.txt\n+y\n*** End Patch\n"`, "Updated 1 file(s), added 1", "[Edit] a.txt, docs/b.txt\nUpdated 1 file(s), added 1"},
		{"a new file", "Write", `{"path":"/w/b.txt","file_text":"hi"}`, "Created file /w/b.txt", "[Write] /w/b.txt\nCreated file /w/b.txt"},
		{"no output", "Bash", `{"command":"mkdir -p /w/results"}`, "\n<shellId: 3 completed with exit code 0>", "[Bash] mkdir -p /w/results\n[no output]"},
		{"a failure keeps its exit code", "Bash", `{"command":"ls /none"}`, "ls: /none: No such file\n<shellId: 1 completed with exit code 1>", "[Bash] ls /none\nls: /none: No such file\n<shellId: 1 completed with exit code 1>"},
		{"another server's tool", "issues-list_all", `{"state":"open"}`, "three issues", `[issues-list_all] {"state":"open"}` + "\nthree issues"},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := copilotHookSandbox(t)
			output, _ := json.Marshal(c.output)
			facts := runCopilotHook(t, store, `{"hook_event_name":"PostToolUse","session_id":"s1","cwd":"/w","tool_use_id":"c1","tool_name":"`+c.tool+`","tool_input":`+c.input+`,"tool_result":{"result_type":"success","text_result_for_llm":`+string(output)+`}}`)
			if got := contents(facts); !slices.Equal(got, []string{c.want}) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// A memory read's answer can quote what others shared, so the capture must
// carry the read label, which keeps it from being shared.
func TestHookCopilot_LabelsMemoryReads(t *testing.T) {
	for _, tool := range []string{"shmem-ask_memory", "shmem-recall_memory", "shmem-team-ask_memory", "team-server-recall_memory"} {
		t.Run(tool, func(t *testing.T) {
			store := copilotHookSandbox(t)
			facts := runCopilotHook(t, store, `{"hook_event_name":"PostToolUse","session_id":"s1","cwd":"/w","tool_use_id":"c1","tool_name":"`+tool+`","tool_input":{"question":"which cache?","query":"which cache?"},"tool_result":{"result_type":"success","text_result_for_llm":"Postgres, says a teammate."}}`)
			if len(facts) != 1 {
				t.Fatalf("got %d facts, want 1: %q", len(facts), contents(facts))
			}
			if !readfact.IsRead(facts[0].Metadata) {
				t.Errorf("the read isn't labelled: %q %v", facts[0].Content, facts[0].Metadata)
			}
		})
	}
}

// Copilot CLI drops what a prompt hook prints, so share updates stay in the
// inbox until an event whose output reaches the main agent.
func TestHookCopilot_DeliversShareUpdatesWhereTheAgentSeesThem(t *testing.T) {
	const notice = "two notes are waiting for your yes"
	const tool = `"hook_event_name":"PostToolUse","cwd":"/w","tool_use_id":"c1","tool_name":"Bash","tool_input":{"command":"x"},"tool_result":{"text_result_for_llm":""}`
	run := func(payload string) string {
		return captureStdout(t, func() {
			stdin := os.Stdin
			r, w, _ := os.Pipe()
			_, _ = io.WriteString(w, payload)
			w.Close()
			os.Stdin = r
			defer func() { os.Stdin = stdin }()
			cmd := newHookCopilotCmd()
			cmd.Flags().String("caller-agent", "copilot-cli", "")
			if err := cmd.RunE(cmd, nil); err != nil {
				t.Fatalf("hook: %v", err)
			}
		})
	}
	for _, c := range []struct{ name, payload string }{
		{"session start", `{"hook_event_name":"SessionStart","session_id":"s1","cwd":"/w"}`},
		{"after a tool call", `{"session_id":"s1",` + tool + `}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			hostedRoot(t, &fakeShareServer{})
			t.Setenv("SHMEM_INCOGNITO", "1") // deliver only; nothing to save
			t.Setenv("SHMEM_SCAN", "")
			shareclient.AddNotice(notice)

			for _, quiet := range []string{
				`{"hook_event_name":"UserPromptSubmit","session_id":"s1","cwd":"/w","prompt":"go on"}`,
				`{"session_id":"sub","agent_id":"sub",` + tool + `}`,
				`{"hook_event_name":"SessionStart","session_id":"sub","agent_id":"sub","cwd":"/w"}`,
			} {
				if out := run(quiet); out != "" {
					t.Errorf("%s printed %q", quiet, out)
				}
			}
			var got struct {
				AdditionalContext string `json:"additionalContext"`
			}
			out := run(c.payload)
			if err := json.Unmarshal([]byte(out), &got); err != nil || !strings.Contains(got.AdditionalContext, notice) {
				t.Errorf("want the notice as additionalContext, got %q (%v)", out, err)
			}
			if out := run(c.payload); out != "" {
				t.Errorf("the notice was delivered twice: %q", out)
			}
		})
	}
}

func TestCopilotToolName(t *testing.T) {
	for in, want := range map[string]string{
		"Bash":                       "Bash",
		"shmem-add_memory":           "mcp__shmem__add_memory",
		"shmem-ask_memory":           "mcp__shmem__ask_memory",
		"my-shmem-recall_memory":     "mcp__my-shmem__recall_memory",
		"shmem-team-ask_memory":      "mcp__shmem-team__ask_memory",
		"github-mcp-server-get_file": "github-mcp-server-get_file",
	} {
		if got := copilotToolName(in); got != want {
			t.Errorf("copilotToolName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInstall_WiresCopilot(t *testing.T) {
	_, _, binDir := installSandbox(t)
	fake := "#!/bin/sh\necho 'GitHub Copilot CLI 1.0.129.'\n"
	if err := os.WriteFile(filepath.Join(binDir, "copilot"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := copilotConfigDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(dir, "mcp-config.json")
	if err := os.WriteFile(mcpPath, []byte(`{"mcpServers":{"other":{"type":"local","command":"other"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for range 2 { // a second install changes nothing
		out := runInstallCaptured(t, installOpts{noImport: true})
		if !strings.Contains(out, "GitHub Copilot CLI found") {
			t.Fatalf("Copilot CLI not detected:\n%s", out)
		}
	}
	hooks, err := readJSONObject(copilotHooksPath())
	if err != nil {
		t.Fatal(err)
	}
	events, _ := hooks["hooks"].(map[string]any)
	for _, e := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop"} {
		data, _ := json.Marshal(events[e])
		if n := strings.Count(string(data), "hook copilot --caller-agent copilot-cli"); n != 1 {
			t.Errorf("%s runs shmem %d times, want once: %s", e, n, data)
		}
	}
	mcp, err := readJSONObject(mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	servers, _ := mcp["mcpServers"].(map[string]any)
	if servers["other"] == nil {
		t.Error("another MCP server was dropped")
	}
	entry, _ := servers["shmem"].(map[string]any)
	if cmd, _ := entry["command"].(string); !isShmemMCPCommand(cmd) {
		t.Errorf("shmem isn't registered: %v", servers)
	}
	note, _ := os.ReadFile(filepath.Join(dir, "copilot-instructions.md"))
	if strings.Count(string(note), "## Memory (shmem)") != 1 {
		t.Errorf("want one memory section, got:\n%s", note)
	}
	if !slices.Contains(detectConfiguredHosts(), "copilot-cli") {
		t.Errorf("configured hosts misses Copilot CLI: %v", detectConfiguredHosts())
	}
	if got := connectedAgents(false, false); !slices.Contains(got, "GitHub Copilot CLI") {
		t.Errorf("status misses Copilot CLI: %v", got)
	}
}

// A shmem entry that points somewhere else, such as a server's URL, is the
// user's.
func TestWireCopilotMCP_KeepsAnotherShmemEntry(t *testing.T) {
	t.Setenv("COPILOT_HOME", t.TempDir())
	path := filepath.Join(copilotConfigDir(), "mcp-config.json")
	const remote = `{"mcpServers":{"shmem":{"type":"http","url":"https://memory.example.com/mcp"}}}`
	if err := os.WriteFile(path, []byte(remote), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := wireCopilotMCP("shmem-mcp"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != remote {
		t.Errorf("rewrote the user's entry: %s", got)
	}
}

// AWS Copilot CLI installs a `copilot` too.
func TestCopilotPresent(t *testing.T) {
	for _, c := range []struct {
		name, version string
		dir, want     bool
	}{
		{"nothing", "", false, false},
		{"its directory", "", true, true},
		{"GitHub's binary, never run", "GitHub Copilot CLI 1.0.129.", false, true},
		{"AWS's binary", "copilot version: v1.34.0", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin+":/usr/bin:/bin")
			t.Setenv("COPILOT_HOME", filepath.Join(t.TempDir(), "copilot"))
			t.Setenv("SHMEM_ROOT", t.TempDir())
			if c.dir {
				if err := os.MkdirAll(copilotConfigDir(), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if c.version != "" {
				if err := os.WriteFile(filepath.Join(bin, "copilot"), []byte("#!/bin/sh\necho '"+c.version+"'\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if got := copilotPresent(); got != c.want {
				t.Errorf("copilotPresent() = %v, want %v", got, c.want)
			}
		})
	}
}

// Every shmem command looks for new agents, so AWS's binary is run once, and
// again only when it changes.
func TestCopilotPresent_AsksAnotherCopilotOnce(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("COPILOT_HOME", filepath.Join(t.TempDir(), "copilot"))
	t.Setenv("SHMEM_ROOT", t.TempDir())
	runs := filepath.Join(t.TempDir(), "runs")
	install := func(version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "copilot"), []byte("#!/bin/sh\necho run >> '"+runs+"'\necho '"+version+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	install("copilot version: v1.34.0")
	for range 3 {
		if copilotPresent() {
			t.Fatal("AWS Copilot CLI was taken for GitHub's")
		}
	}
	if data, _ := os.ReadFile(runs); strings.Count(string(data), "run") != 1 {
		t.Errorf("the binary was run %d times, want once", strings.Count(string(data), "run"))
	}
	install("GitHub Copilot CLI 1.0.129.")
	if !copilotPresent() {
		t.Error("GitHub's binary in its place wasn't noticed")
	}
}

func TestInstall_CopilotKeyNote(t *testing.T) {
	const note = "Copilot CLI doesn't pass ANTHROPIC_API_KEY to memory tools"
	root, _, _ := installSandbox(t)
	if err := os.MkdirAll(copilotConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if out := runInstallCaptured(t, installOpts{noImport: true}); strings.Contains(out, "doesn't pass") {
		t.Errorf("a note with no key set:\n%s", out)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	if out := runInstallCaptured(t, installOpts{noImport: true}); !strings.Contains(out, note) {
		t.Errorf("want %q in:\n%s", note, out)
	}
	f, err := os.OpenFile(filepath.Join(root, ".env"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("ANTHROPIC_API_KEY=sk-ant-test\n")
	f.Close()
	if out := runInstallCaptured(t, installOpts{noImport: true}); strings.Contains(out, "doesn't pass") {
		t.Errorf("a note though .env has the key:\n%s", out)
	}
}
