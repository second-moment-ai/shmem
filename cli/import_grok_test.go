package cli

import (
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// grokUpdateAt builds one updates.jsonl line: an update of the given kind
// at sec seconds past a fixed start, with the kind's fields in fields.
func grokUpdateAt(sec int64, kind string, fields map[string]any) map[string]any {
	const start = 1797266732 // 2026-12-14T16:45:32Z
	update := map[string]any{"sessionUpdate": kind}
	for k, v := range fields {
		update[k] = v
	}
	method := "session/update"
	switch kind {
	case "hook_execution", "turn_completed":
		method = "_x.ai/session/update"
	}
	return map[string]any{
		"timestamp":    start + sec,
		"timestamp_us": (start + sec) * 1_000_000,
		"method":       method,
		"params":       map[string]any{"sessionId": "s", "update": update},
	}
}

func grokText(text string) map[string]any {
	return map[string]any{"content": map[string]any{"type": "text", "text": text}}
}

// grokPrompt is a user_message_chunk's fields for the n-th prompt.
func grokPrompt(n int, text string) map[string]any {
	f := grokText(text)
	f["_meta"] = map[string]any{"promptIndex": n}
	return f
}

func grokToolCall(id, name string, input map[string]any) map[string]any {
	return map[string]any{
		"toolCallId": id, "title": name, "rawInput": input,
		"_meta": map[string]any{"x.ai/tool": map[string]any{"name": name}},
	}
}

// writeGrokSession writes a session directory under grokHome for cwd, with
// a summary.json unless kind is "".
func writeGrokSession(t *testing.T, grokHome, cwd, id, kind string, updates ...any) string {
	t.Helper()
	dir := filepath.Join(grokHome, "sessions", url.PathEscape(cwd), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if kind != "" {
		summary := `{"info":{"id":"` + id + `","cwd":"` + cwd + `"},"session_kind":"` + kind + `"}`
		if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSONL(t, filepath.Join(dir, "updates.jsonl"), updates...)
	return dir
}

func TestParseGrokSession_TurnsAndToolCalls(t *testing.T) {
	home := t.TempDir()
	dir := writeGrokSession(t, home, "/Users/me/repos/app", "sess-1", "headless",
		grokUpdateAt(0, "hook_execution", map[string]any{"event_name": "user_prompt_submit"}),
		grokUpdateAt(1, "user_message_chunk", grokPrompt(0, "Why does the deploy script reload nginx twice?")),
		grokUpdateAt(2, "agent_thought_chunk", grokText("I should read the deploy script before answering.")),
		grokUpdateAt(3, "agent_message_chunk", grokText("I'll read the deploy script ")),
		grokUpdateAt(3, "hook_execution", map[string]any{"event_name": "pre_tool_use"}),
		grokUpdateAt(3, "agent_message_chunk", grokText("to see where it reloads.")),
		grokUpdateAt(4, "tool_call", grokToolCall("c0", "read_file", map[string]any{"target_file": "/Users/me/repos/app/deploy.sh"})),
		grokUpdateAt(5, "tool_call_update", map[string]any{"toolCallId": "c0", "status": "completed",
			"rawOutput": map[string]any{"type": "ReadFile"}}),
		grokUpdateAt(6, "tool_call", grokToolCall("c1", "use_tool", map[string]any{
			"tool_name": "shmem__recall_memory", "tool_input": map[string]any{"query": "nginx reload"}})),
		grokUpdateAt(7, "agent_message_chunk", grokText("It reloads once from the script and once from cron.")),
		grokUpdateAt(8, "turn_completed", map[string]any{"stop_reason": "end_turn"}),
		grokUpdateAt(9, "user_message_chunk", grokPrompt(1, "/compact")),
		grokUpdateAt(10, "user_message_chunk", grokPrompt(2, "ok, ")),
		grokUpdateAt(10, "user_message_chunk", grokPrompt(2, "ship it")),
	)
	facts, err := parseGrokSession(grokSessionInfo{Dir: dir, SessionID: "sess-1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		src     types.Source
		content string
	}
	want := []row{
		{types.SourceUser, "Why does the deploy script reload nginx twice?"},
		{types.SourceLLM, "I'll read the deploy script to see where it reloads."},
		{types.SourceTool, `[read_file] {"target_file":"/Users/me/repos/app/deploy.sh"}`},
		{types.SourceTool, `[shmem__recall_memory] {"tool_input":{"query":"nginx reload"},"tool_name":"shmem__recall_memory"}`},
		{types.SourceLLM, "It reloads once from the script and once from cron."},
		{types.SourceUser, "ok, ship it"},
	}
	if len(facts) != len(want) {
		t.Fatalf("got %d facts, want %d: %q", len(facts), len(want), factContents(facts))
	}
	for i, w := range want {
		f := facts[i]
		if f.Source != w.src || f.Content != w.content {
			t.Errorf("fact %d = (%s) %q, want (%s) %q", i, f.Source, f.Content, w.src, w.content)
		}
		if f.CallerAgent != caller.Grok || f.Metadata["imported_from"] != "grok" || f.Metadata["session_id"] != "sess-1" {
			t.Errorf("fact %d: agent %q, metadata %v", i, f.CallerAgent, f.Metadata)
		}
	}
	if got, want := facts[0].Timestamp, time.Unix(1797266733, 0).UTC(); !got.Equal(want) {
		t.Errorf("prompt timestamp = %s, want %s", got, want)
	}
}

// A subagent's session opens with the parent model's prompt, which is
// saved as the agent's words, as the capture hook saves it.
func TestParseGrokSession_SubagentPromptIsTheAgents(t *testing.T) {
	home := t.TempDir()
	writeGrokSession(t, home, "/Users/me/repos/app", "child-1", "subagent",
		grokUpdateAt(1, "user_message_chunk", grokText("Child task: find where the cert is written.")),
		grokUpdateAt(2, "agent_message_chunk", grokText("The cert is written in deploy.sh, before the reload.")),
		grokUpdateAt(3, "turn_completed", map[string]any{"stop_reason": "end_turn"}),
	)
	sessions, err := discoverGrokSessions(filepath.Join(home, "sessions"), time.Time{})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("discover = %v, %v; want one session", sessions, err)
	}
	if !sessions[0].Subagent {
		t.Fatalf("session_kind subagent not read: %+v", sessions[0])
	}
	facts, err := parseGrokSession(sessions[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2: %q", len(facts), factContents(facts))
	}
	if facts[0].Source != types.SourceLLM || facts[0].Metadata["origin"] != "agent" {
		t.Errorf("subagent prompt saved as (%s) origin %q, want llm with origin agent", facts[0].Source, facts[0].Metadata["origin"])
	}
}

func TestDiscoverGrokSessions(t *testing.T) {
	home := t.TempDir()
	sessionsDir := filepath.Join(home, "sessions")
	if got, err := discoverGrokSessions(sessionsDir, time.Time{}); err != nil || len(got) != 0 {
		t.Fatalf("missing dir: got %v, %v", got, err)
	}
	withSummary := writeGrokSession(t, home, "/Users/me/repos/app", "a", "interactive",
		grokUpdateAt(1, "user_message_chunk", grokText("hello there")))
	// No summary.json: the cwd comes from the directory's encoded name.
	writeGrokSession(t, home, "/Users/me/repos/other app", "b", "",
		grokUpdateAt(1, "user_message_chunk", grokText("hello again")))
	// A directory without an update log is not a session.
	if err := os.MkdirAll(filepath.Join(sessionsDir, url.PathEscape("/Users/me/repos/app"), "empty"), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := discoverGrokSessions(sessionsDir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	cwds := map[string]string{}
	for _, s := range got {
		cwds[s.SessionID] = s.Cwd
	}
	if len(got) != 2 || cwds["a"] != "/Users/me/repos/app" || cwds["b"] != "/Users/me/repos/other app" {
		t.Errorf("discovered %v, want sessions a and b with their cwds", cwds)
	}
	if name := grokProjectName(cwds["a"]); name != "app" {
		t.Errorf("project for %s = %q, want app", cwds["a"], name)
	}
	if name := grokProjectName(""); name != "default" {
		t.Errorf("project for no cwd = %q, want default", name)
	}

	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(withSummary, "updates.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	got, err = discoverGrokSessions(sessionsDir, time.Now().Add(-time.Hour))
	if err != nil || len(got) != 1 || got[0].SessionID != "b" {
		t.Errorf("since an hour ago: got %v, %v; want only session b", got, err)
	}
}

func TestProbeGrok(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	if p := probeGrok(); p != nil {
		t.Fatalf("probe with no sessions = %+v, want nil", p)
	}
	writeGrokSession(t, home, "/Users/me/repos/app", "a", "interactive",
		grokUpdateAt(1, "user_message_chunk", grokText("hello there")))
	p := probeGrok()
	if p == nil || p.summary != "1 session" || p.hint != "shmem import --from grok" {
		t.Fatalf("probe = %+v, want one session and the grok hint", p)
	}
	if !autoImportHints[p.hint] {
		t.Errorf("install does not auto-run %q", p.hint)
	}
	if _, ok := importersByHint[p.hint]; !ok {
		t.Errorf("importersByHint has no runner for %q", p.hint)
	}
	if agentConnectImports[caller.Grok] != p.hint {
		t.Errorf("agentConnectImports[grok] = %q, want %q", agentConnectImports[caller.Grok], p.hint)
	}
}

// An import over a session the hooks captured live adds only what they
// did not save: the hook's tool fact starts with the importer's line for
// the call, and the prompt and final reply match outright.
func TestRunImportGrok_EndToEndAndLiveCaptureDedup(t *testing.T) {
	grokHome := t.TempDir()
	t.Setenv("GROK_HOME", grokHome)
	shmemHome := t.TempDir()
	t.Setenv("HOME", shmemHome)
	t.Setenv("SHMEM_ROOT", "")

	now := time.Now().Unix() - 1797266732
	writeGrokSession(t, grokHome, "/Users/me/repos/app", "sess-live", "headless",
		grokUpdateAt(now, "user_message_chunk", grokText("How many lines are in notes.txt?")),
		grokUpdateAt(now+1, "agent_message_chunk", grokText("I'll count the lines with wc.")),
		grokUpdateAt(now+2, "tool_call", grokToolCall("c0", "run_terminal_command",
			map[string]any{"command": "wc -l notes.txt", "description": "count lines"})),
		grokUpdateAt(now+3, "agent_message_chunk", grokText("notes.txt has 10 lines.")),
	)

	unifiedDir := filepath.Join(shmemHome, ".shmem", "db")
	memDB, err := db.Open(unifiedDir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open unified db: %v", err)
	}
	live := func(src types.Source, content string) types.Fact {
		return types.Fact{ID: types.NewFactID(), Content: content, Source: src, Timestamp: time.Now(),
			Project: "e2etarget", CallerAgent: caller.Grok, Metadata: map[string]string{"session_id": "sess-live"}}
	}
	for _, f := range []types.Fact{
		live(types.SourceUser, "How many lines are in notes.txt?"),
		live(types.SourceTool, `[run_terminal_command] {"command":"wc -l notes.txt","description":"count lines"}`+"\n"+`{"type":"Bash","exit_code":0}`),
		live(types.SourceLLM, "notes.txt has 10 lines."),
	} {
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	count := func() []types.Fact {
		t.Helper()
		memDB, err := db.Open(unifiedDir, llm.NewMockLLM(), nil)
		if err != nil {
			t.Fatalf("open unified db: %v", err)
		}
		defer memDB.Close()
		all, err := memDB.Store.All()
		if err != nil {
			t.Fatal(err)
		}
		return all
	}

	if err := runImportGrok(time.Time{}, false, "e2etarget"); err != nil {
		t.Fatalf("runImportGrok: %v", err)
	}
	all := count()
	var imported []types.Fact
	for _, f := range all {
		if f.Metadata["imported_from"] == "grok" {
			imported = append(imported, f)
		}
	}
	if len(all) != 4 || len(imported) != 1 || !strings.Contains(imported[0].Content, "count the lines with wc") {
		t.Fatalf("after import: %d facts, imported %q; want the three live ones and the interim reply", len(all), factContents(imported))
	}
	if imported[0].Project != "e2etarget" {
		t.Errorf("imported fact's project = %q, want e2etarget", imported[0].Project)
	}

	if err := runImportGrok(time.Time{}, false, "e2etarget"); err != nil {
		t.Fatalf("runImportGrok again: %v", err)
	}
	if n := len(count()); n != 4 {
		t.Errorf("a second import left %d facts, want 4", n)
	}
}

func TestRunImportGrok_MissingDir(t *testing.T) {
	t.Setenv("GROK_HOME", filepath.Join(t.TempDir(), "nothing-here"))
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "shmem"))
	if err := runImportGrok(time.Time{}, false, ""); err != nil {
		t.Fatalf("runImportGrok with no Grok data: %v", err)
	}
}

// A reply still streaming when the import runs is left for a later import,
// which gets all of it; in a session that has gone quiet it is imported.
func TestParseGrokSession_LeavesAReplyStillStreaming(t *testing.T) {
	home := t.TempDir()
	dir := writeGrokSession(t, home, "/Users/me/repos/app", "sess-1", "interactive",
		grokUpdateAt(1, "user_message_chunk", grokPrompt(0, "Why does the deploy script reload nginx twice?")),
		grokUpdateAt(2, "agent_message_chunk", grokText("It reloads once from the script and ")),
	)
	s := grokSessionInfo{Dir: dir, SessionID: "sess-1", Live: true}
	facts, err := parseGrokSession(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].Source != types.SourceUser {
		t.Errorf("live session: got %q, want only the prompt", factContents(facts))
	}
	s.Live = false
	if facts, _ = parseGrokSession(s, nil); len(facts) != 2 {
		t.Errorf("quiet session: got %q, want the prompt and the reply", factContents(facts))
	}

	sessions, err := discoverGrokSessions(filepath.Join(home, "sessions"), time.Time{})
	if err != nil || len(sessions) != 1 || !sessions[0].Live {
		t.Fatalf("a log written just now: %+v, %v; want one live session", sessions, err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "updates.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	if sessions, _ = discoverGrokSessions(filepath.Join(home, "sessions"), time.Time{}); len(sessions) != 1 || sessions[0].Live {
		t.Errorf("a log an hour old: %+v; want one session, not live", sessions)
	}
}

// `shmem import --auto --dry-run` previews: it writes nothing.
func TestImportAuto_DryRunWritesNothing(t *testing.T) {
	grokHome := t.TempDir()
	t.Setenv("GROK_HOME", grokHome)
	shmemHome := t.TempDir()
	t.Setenv("HOME", shmemHome)
	t.Setenv("SHMEM_ROOT", "")
	writeGrokSession(t, grokHome, "/Users/me/repos/app", "sess-1", "headless",
		grokUpdateAt(1, "user_message_chunk", grokPrompt(0, "How many lines are in notes.txt?")),
		grokUpdateAt(2, "agent_message_chunk", grokText("notes.txt has 10 lines in total.")),
		grokUpdateAt(3, "turn_completed", nil),
	)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(grokHome, "sessions", url.PathEscape("/Users/me/repos/app"), "sess-1", "updates.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	probes := []importProbe{*probeGrok()}

	if err := runAllImports(probes, io.Discard, time.Time{}, true, "autotarget"); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(shmemHome, ".shmem", "projects", "autotarget")); err == nil {
		t.Error("a dry run created the target project")
	}
	facts := func() int {
		t.Helper()
		memDB, err := db.Open(filepath.Join(shmemHome, ".shmem", "db"), llm.NewMockLLM(), nil)
		if err != nil {
			t.Fatalf("open unified db: %v", err)
		}
		defer memDB.Close()
		all, err := memDB.Store.All()
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	if n := facts(); n != 0 {
		t.Fatalf("a dry run stored %d facts", n)
	}
	if err := runAllImports(probes, io.Discard, time.Time{}, false, "autotarget"); err != nil {
		t.Fatalf("import: %v", err)
	}
	if n := facts(); n != 2 {
		t.Errorf("the real run stored %d facts, want 2", n)
	}
}
