package cli

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// Synthetic Claude Code transcript entries.

func tUser(uuid, parent, text string) map[string]any {
	return map[string]any{"type": "user", "uuid": uuid, "parentUuid": nilIfEmpty(parent), "promptId": "p-" + uuid,
		"message": map[string]any{"role": "user", "content": text}}
}

func tAttach(uuid, parent string) map[string]any {
	return map[string]any{"type": "attachment", "uuid": uuid, "parentUuid": nilIfEmpty(parent),
		"attachment": map[string]any{"type": "environment"}}
}

func tSystem(uuid, parent string) map[string]any {
	return map[string]any{"type": "system", "uuid": uuid, "parentUuid": nilIfEmpty(parent), "subtype": "stop_hook_summary"}
}

func tAssistant(uuid, parent string, block map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "uuid": uuid, "parentUuid": nilIfEmpty(parent),
		"message": map[string]any{"role": "assistant", "content": []any{block}}}
}

func tThinking(uuid, parent string) map[string]any {
	return tAssistant(uuid, parent, map[string]any{"type": "thinking", "thinking": "hmm"})
}

func tText(uuid, parent, text string) map[string]any {
	return tAssistant(uuid, parent, map[string]any{"type": "text", "text": text})
}

func tToolUse(uuid, parent, id string) map[string]any {
	return tAssistant(uuid, parent, map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "ls"}})
}

func tResult(uuid, parent, toolUseID, output string) map[string]any {
	return map[string]any{"type": "user", "uuid": uuid, "parentUuid": nilIfEmpty(parent), "sourceToolAssistantUUID": parent,
		"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": toolUseID, "content": output}}}}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func writeTreeTranscript(t *testing.T, path string, entries ...map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	// Bookkeeping lines without a uuid sit between entries in real files.
	b.WriteString(`{"type":"queue-operation","operation":"enqueue"}` + "\n")
	for _, e := range entries {
		line, _ := json.Marshal(e)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// One turn: prompt, thinking, an interim text, a Bash call, an Agent call,
// the final reply, and the stop-hook summary line.
func turnOne() []map[string]any {
	return []map[string]any{
		tUser("u1", "", "why is the burst clamp failing?"),
		tAttach("at1", "u1"),
		tThinking("a0", "at1"),
		tText("a1", "a0", "Let me look."),
		tToolUse("a2", "a1", "toolu_1"),
		tResult("r1", "a2", "toolu_1", "limiter.go"),
		tToolUse("a3", "r1", "toolu_agent"),
		tResult("r2", "a3", "toolu_agent", "subagent report"),
		tText("a4", "r2", "The limiter resets its bucket on every deploy, so the clamp never engages."),
		tSystem("s1", "a4"),
	}
}

func payloadJSON(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	return b
}

func TestMessageFields_ThreeHookKinds(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "sess.jsonl")

	cases := []struct {
		name               string
		kind               int
		entries            []map[string]any
		payload            map[string]any
		msg, parent, toolU string
	}{
		{"first tool call skips interim text and thinking", msgHookTool, turnOne(),
			map[string]any{"tool_use_id": "toolu_1"}, "a2", "u1", "toolu_1"},
		{"second tool call parents on the first via its result", msgHookTool, turnOne(),
			map[string]any{"tool_use_id": "toolu_agent"}, "a3", "a2", "toolu_agent"},
		{"reply matches last_assistant_message", msgHookReply, turnOne(),
			map[string]any{"last_assistant_message": "The limiter resets its bucket on every deploy, so the clamp never engages."}, "a4", "a3", ""},
		{"reply without last_assistant_message takes the last text", msgHookReply, turnOne(),
			map[string]any{}, "a4", "a3", ""},
		{"prompt already written parents on the previous reply", msgHookPrompt,
			append(turnOne(), tUser("u2", "s1", "and the retry path?")),
			map[string]any{"prompt": "and the retry path?"}, "u2", "a4", ""},
		{"prompt not yet written: no id, parent from the leaf", msgHookPrompt, turnOne(),
			map[string]any{"prompt": "and the retry path?"}, "", "a4", ""},
		{"repeated prompt text never matches the previous turn", msgHookPrompt, turnOne(),
			map[string]any{"prompt": "why is the burst clamp failing?"}, "", "a4", ""},
	}
	for _, c := range cases {
		writeTreeTranscript(t, tp, c.entries...)
		c.payload["transcript_path"] = tp
		got := messageFields(c.kind, caller.ClaudeCode, payloadJSON(c.payload), nil)
		if got[types.MetaMessageID] != c.msg || got[types.MetaParentMessageID] != c.parent || got[types.MetaToolUseID] != c.toolU {
			t.Errorf("%s: got %v, want message %q parent %q tool %q", c.name, got, c.msg, c.parent, c.toolU)
		}
	}
}

// Claude Code writes each content block of a model response as its own
// transcript entry: parallel tool calls have different uuids but share the
// response's message.id, which a tool fact records as its response id.
func TestMessageFields_ResponseID(t *testing.T) {
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	inResponse := func(e map[string]any, id string) map[string]any {
		e["message"].(map[string]any)["id"] = id
		return e
	}
	writeTreeTranscript(t, tp,
		tUser("u1", "", "why is the burst clamp failing?"),
		inResponse(tToolUse("a1", "u1", "toolu_ask"), "msg_resp1"),
		inResponse(tToolUse("a2", "a1", "toolu_grep"), "msg_resp1"),
		tResult("r1", "a1", "toolu_ask", "an answer"),
		tResult("r2", "a2", "toolu_grep", "limiter.go"),
		inResponse(tToolUse("a3", "r2", "toolu_edit"), "msg_resp2"),
	)
	for _, c := range []struct{ tool, msg, response string }{
		{"toolu_ask", "a1", "msg_resp1"},
		{"toolu_grep", "a2", "msg_resp1"},
		{"toolu_edit", "a3", "msg_resp2"},
	} {
		got := messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
			"transcript_path": tp, "tool_use_id": c.tool}), nil)
		if got[types.MetaMessageID] != c.msg || got[types.MetaResponseID] != c.response {
			t.Errorf("%s: message %q response %q, want %q %q", c.tool, got[types.MetaMessageID], got[types.MetaResponseID], c.msg, c.response)
		}
	}
}

// A subagent's hook names the session's transcript and its agent_id; its
// entries are in subagents/agent-<id>.jsonl, and the meta file beside it
// names the Agent call that spawned it.
func TestMessageFields_Subagent(t *testing.T) {
	dir := t.TempDir()
	tp := filepath.Join(dir, "sess.jsonl")
	writeTreeTranscript(t, tp, turnOne()...)
	sub := filepath.Join(dir, "sess", "subagents", "agent-ag1.jsonl")
	writeTreeTranscript(t, sub,
		tUser("su0", "", "Find where the limiter resets."),
		tThinking("st0", "su0"),
		tToolUse("sa1", "st0", "toolu_s1"),
		tResult("sr1", "sa1", "toolu_s1", "limiter.go:42"),
		tToolUse("sa2", "sr1", "toolu_s2"),
	)
	if err := os.WriteFile(filepath.Join(dir, "sess", "subagents", "agent-ag1.meta.json"),
		[]byte(`{"agentType":"general-purpose","toolUseId":"toolu_agent"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "agent_id": "ag1", "tool_use_id": "toolu_s2"}), nil)
	want := map[string]string{types.MetaMessageID: "sa2", types.MetaParentMessageID: "sa1",
		types.MetaToolUseID: "toolu_s2", types.MetaParentToolUseID: "toolu_agent"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	got = messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "agent_id": "ag1", "tool_use_id": "toolu_s1"}), nil)
	if got[types.MetaParentMessageID] != "su0" {
		t.Errorf("subagent root call parent = %q, want the task prompt su0", got[types.MetaParentMessageID])
	}
}

// The target is far beyond the first tail window: the hook widens once.
// Its parent is further back still, past what the first window held.
func TestMessageFields_BeyondFirstWindow(t *testing.T) {
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	entries := []map[string]any{
		tUser("u1", "", "audit every handler"),
		tToolUse("a1", "u1", "toolu_old"),
		tResult("r1", "a1", "toolu_old", "ok"),
	}
	parent := "r1"
	big := strings.Repeat("x", 8<<10)
	for i := 0; i < 64; i++ { // ~512 KB of later calls
		a, r := "fa"+itoa(i), "fr"+itoa(i)
		entries = append(entries, tToolUse(a, parent, "toolu_f"+itoa(i)), tResult(r, a, "toolu_f"+itoa(i), big))
		parent = r
	}
	writeTreeTranscript(t, tp, entries...)
	if fi, _ := os.Stat(tp); fi.Size() <= transcriptTailBytes {
		t.Fatalf("transcript is %d bytes, not past the first window", fi.Size())
	}
	got := messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "tool_use_id": "toolu_old"}), nil)
	if got[types.MetaMessageID] != "a1" || got[types.MetaParentMessageID] != "u1" {
		t.Errorf("got %v, want message a1 parent u1", got)
	}
	// A recent call is found in the first window with its parent.
	got = messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "tool_use_id": "toolu_f63"}), nil)
	if got[types.MetaMessageID] != "fa63" || got[types.MetaParentMessageID] != "fa62" {
		t.Errorf("got %v, want message fa63 parent fa62", got)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// No transcript, or another harness: no message keys, no error.
func TestMessageFields_DegradesSilently(t *testing.T) {
	missing := payloadJSON(map[string]any{"transcript_path": filepath.Join(t.TempDir(), "gone.jsonl"), "tool_use_id": "toolu_1"})
	got := messageFields(msgHookTool, caller.ClaudeCode, missing, map[string]string{"k": "v"})
	if got["k"] != "v" || got[types.MetaMessageID] != "" || got[types.MetaParentMessageID] != "" {
		t.Errorf("missing transcript: %v", got)
	}
	if got[types.MetaToolUseID] != "toolu_1" {
		t.Errorf("tool_use_id comes from the payload, transcript or not: %v", got)
	}
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	writeTreeTranscript(t, tp, turnOne()...)
	got = messageFields(msgHookTool, caller.Codex, payloadJSON(map[string]any{"transcript_path": tp, "tool_use_id": "toolu_1"}), nil)
	if len(got) != 0 {
		t.Errorf("codex hook got message keys: %v", got)
	}
}

// A replayed Stop (a resumed session firing it again for the same reply)
// is skipped as dup_message; a tool call replayed is skipped by tool-use
// id. The facts carry the message keys and land in the store's tree.
func TestHookDupMessageSkipsReplay(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	writeTreeTranscript(t, tp, turnOne()...)

	tool := map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "grep -rn reset limiter.go"},
		"tool_response": map[string]any{"stdout": "limiter.go:42: bucket.Reset() on deploy"},
		"tool_use_id":   "toolu_1", "session_id": "S", "cwd": cwd, "transcript_path": tp}
	stop := map[string]any{"last_assistant_message": "The limiter resets its bucket on every deploy, so the clamp never engages.",
		"session_id": "S", "cwd": cwd, "transcript_path": tp}

	lastRun := func() usage.HookRun {
		t.Helper()
		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		runs, _ := d.RecentHookRuns(1)
		if len(runs) == 0 {
			t.Fatal("no hook run")
		}
		return runs[0]
	}

	for i, step := range []struct {
		cmd     func() error
		outcome string
		reason  string
	}{
		{func() error { return runHookCmd(t, newHookToolUseCmd(), tool) }, usage.HookSaved, ""},
		{func() error { return runHookCmd(t, newHookResponseCmd(), stop) }, usage.HookSaved, ""},
		{func() error { return runHookCmd(t, newHookToolUseCmd(), tool) }, usage.HookSkipped, skipDupMessage},
		{func() error { return runHookCmd(t, newHookResponseCmd(), stop) }, usage.HookSkipped, skipDupMessage},
	} {
		if err := step.cmd(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if r := lastRun(); r.Outcome != step.outcome || r.SkipReason != step.reason {
			t.Errorf("step %d: run %s/%s, want %s/%s", i, r.Outcome, r.SkipReason, step.outcome, step.reason)
		}
	}

	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	toolFact, _ := s.FactByMessage("S", "a2")
	reply, _ := s.FactByMessage("S", "a4")
	if toolFact == "" || reply == "" {
		t.Fatalf("facts by message: tool %q reply %q", toolFact, reply)
	}
	// The Agent call (a3) ran no hook here, so it has no fact: the reply
	// links past it to the saved call.
	f, _ := s.Get(reply)
	if f.Metadata[types.MetaParentMessageID] != "a2" || f.Metadata[types.MetaParentFactID] != string(toolFact) {
		t.Errorf("reply parent = %q / %q, want a2 / %q", f.Metadata[types.MetaParentMessageID],
			f.Metadata[types.MetaParentFactID], toolFact)
	}
}

// bashRun runs the PostToolUse hook for a Bash call of command.
func bashRun(t *testing.T, toolUseID, command, cwd string) {
	t.Helper()
	if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
		"tool_name":     "Bash",
		"tool_input":    map[string]any{"command": command},
		"tool_response": map[string]any{"stdout": "Cursor pagination, decided in the API review."},
		"tool_use_id":   toolUseID, "session_id": "S", "cwd": cwd,
	}); err != nil {
		t.Fatal(err)
	}
}

func cliRead(t *testing.T, dbPath, id, cwd, query string, ago time.Duration) {
	t.Helper()
	d, err := usage.OpenWriter(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	at := time.Now().Add(-ago)
	if err := d.InsertRead(&usage.Read{ID: id, Surface: usage.SurfaceCLI, CwdHash: usage.HashCwd(cwd),
		CLIJoinHash: usage.HashCLIJoin(query), Time: at}, usage.RowAt(usage.KindAsk, "succeeded", at)); err != nil {
		t.Fatal(err)
	}
}

func joinedCall(t *testing.T, dbPath, readID string) string {
	t.Helper()
	tu, _ := joinedRead(t, dbPath, readID)
	return tu
}

// joinedRead is the tool-use id and session of the read's activity_log
// row.
func joinedRead(t *testing.T, dbPath, readID string) (toolUseID, session string) {
	t.Helper()
	d, err := usage.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	reads, _ := d.RecentReads(50)
	for _, r := range reads {
		if r.ID == readID {
			if r.ToolUseID != "" && (r.SessionID != "S" || r.SessionSource != usage.SessionToolUseJoin) {
				t.Errorf("read %s joined to %s with session %q/%q, want S/tool_use_join", readID, r.ToolUseID, r.SessionID, r.SessionSource)
			}
			return r.ToolUseID, r.SessionID
		}
	}
	t.Fatalf("no read %s", readID)
	return "", ""
}

// Bash calls running `shmem ask` overlap: each hook joins the read of its
// own question, whichever hook fires first. A command that only mentions
// shmem ask takes nothing, and an unparseable one ($(...)) takes a read
// only when it is the lone one waiting.
func TestHookBashReadJoin(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()
	cliRead(t, dbPath, "r_a", cwd, "what did we decide about pagination?", 3*time.Second)
	cliRead(t, dbPath, "r_b", cwd, "why does the burst clamp fail", 2*time.Second)

	bashRun(t, "toolu_B", `cd repo && shmem ask --since 7d why does the burst clamp fail 2>&1 | head -40`, cwd)
	bashRun(t, "toolu_A", `shmem ask -p shmem "what did we decide about pagination?"`, cwd)
	bashRun(t, "toolu_grep", `grep -rn "shmem ask" docs/`, cwd)
	if a, b := joinedCall(t, dbPath, "r_a"), joinedCall(t, dbPath, "r_b"); a != "toolu_A" || b != "toolu_B" {
		t.Errorf("r_a joined to %q, r_b to %q; want toolu_A, toolu_B", a, b)
	}

	// Unparseable: with two reads waiting, neither is taken.
	cliRead(t, dbPath, "r_c", cwd, "q one", time.Second)
	cliRead(t, dbPath, "r_d", cwd, "q two", time.Second)
	bashRun(t, "toolu_sub", `shmem ask "$(cat question.txt)"`, cwd)
	if c, d := joinedCall(t, dbPath, "r_c"), joinedCall(t, dbPath, "r_d"); c != "" || d != "" {
		t.Errorf("ambiguous unparseable call joined r_c=%q r_d=%q", c, d)
	}
	// With exactly one waiting (r_d joined by its question first), it is.
	bashRun(t, "toolu_d", `shmem ask q two`, cwd)
	bashRun(t, "toolu_sub2", `shmem ask "$(cat question.txt)"`, cwd)
	if c := joinedCall(t, dbPath, "r_c"); c != "toolu_sub2" {
		t.Errorf("lone read joined to %q, want toolu_sub2", c)
	}
	// The join changed only the reads' rows: the hooks' own inserts and
	// any other row keep no tool-use id.
	raw, err := sql.Open("sqlite", "file:"+usage.Path(dbPath)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(`SELECT count(*) FROM activity_log WHERE tool_use_id <> '' AND read_id IS NULL`).Scan(&n); err != nil || n != 0 {
		t.Errorf("non-read rows with a tool-use id = %d, %v", n, err)
	}
}

// A UserPromptSubmit whose prompt entry is not in the transcript, delivered
// twice (a resumed session replaying it): one fact, then dup_message, by
// the prompt's parent and text hash.
func TestHookPromptReplayWithoutEntry(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	writeTreeTranscript(t, tp, turnOne()...)
	in := map[string]any{"prompt": "and the retry path, does it reset too?", "session_id": "S", "cwd": cwd, "transcript_path": tp}
	var runs []usage.HookRun
	for i := 0; i < 2; i++ {
		if err := runHookCmd(t, newHookUserMessageCmd(), in); err != nil {
			t.Fatal(err)
		}
	}
	d, err := usage.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	runs, _ = d.RecentHookRuns(2)
	d.Close()
	// Newest first.
	if len(runs) != 2 || runs[1].Outcome != usage.HookSaved || runs[0].Outcome != usage.HookSkipped || runs[0].SkipReason != skipDupMessage {
		t.Fatalf("runs = %+v, want saved then dup_message", runs)
	}
	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f, err := s.Get(types.FactID(runs[1].FactID))
	if err != nil || f == nil {
		t.Fatalf("saved fact: %v", err)
	}
	if f.Metadata[types.MetaMessageID] != "" || f.Metadata[types.MetaParentMessageID] != "a4" || f.Metadata[types.MetaPromptHash] == "" {
		t.Errorf("prompt fact metadata = %v", f.Metadata)
	}
	// A different prompt in the same place is not a duplicate.
	in["prompt"] = "and what about the cache?"
	if err := runHookCmd(t, newHookUserMessageCmd(), in); err != nil {
		t.Fatal(err)
	}
	d, _ = usage.OpenReadOnly(dbPath)
	runs, _ = d.RecentHookRuns(1)
	d.Close()
	if runs[0].Outcome != usage.HookSaved {
		t.Errorf("a new prompt was skipped: %+v", runs[0])
	}
}

func TestShmemReadCmd(t *testing.T) {
	for cmd, want := range map[string]bool{
		`shmem ask "x"`:                true,
		`cd a && shmem query foo`:      true,
		`./bin/shmem ask "x"`:          true,
		`SHMEM_DB_PATH=/tmp shmem ask`: true,
		`shmem add "x"`:                false,
		`echo shmemask`:                false,
		`grep "shmem asks" notes.md`:   false,
	} {
		if got := shmemReadCmd.MatchString(cmd); got != want {
			t.Errorf("%q: %v, want %v", cmd, got, want)
		}
	}
}

// The hooks build a session's tree from the transcript, and `shmem trace`
// prints the chain from the root to a fact.
func TestTraceCmd(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	writeTreeTranscript(t, tp, turnOne()...)
	base := map[string]any{"session_id": "S", "cwd": cwd, "transcript_path": tp}
	with := func(kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	steps := []struct {
		cmd func() *cobra.Command
		in  map[string]any
	}{
		{newHookToolUseCmd, with("tool_name", "Bash", "tool_use_id", "toolu_1",
			"tool_input", map[string]any{"command": "grep -rn reset limiter.go"},
			"tool_response", map[string]any{"stdout": "limiter.go:42: bucket.Reset() on deploy"})},
		{newHookToolUseCmd, with("tool_name", "Agent", "tool_use_id", "toolu_agent",
			"tool_input", map[string]any{"prompt": "Find where the limiter resets."},
			"tool_response", map[string]any{"content": "It resets in the deploy hook, limiter.go:42."})},
		{newHookResponseCmd, with("last_assistant_message", "The limiter resets its bucket on every deploy, so the clamp never engages.")},
		{newHookUserMessageCmd, with("prompt", "and the retry path, does it reset too?")},
	}
	for i, st := range steps {
		if i == 3 { // the next prompt is written before its hook runs
			writeTreeTranscript(t, tp, append(turnOne(), tUser("u2", "s1", "and the retry path, does it reset too?"))...)
		}
		if err := runHookCmd(t, st.cmd(), st.in); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, m := range []string{"a2", "a3", "a4", "u2"} {
		id, _ := s.FactByMessage("S", m)
		if id == "" {
			t.Fatalf("no fact for message %s", m)
		}
		want = append(want, string(id))
	}
	s.Close()

	cmd := newTraceCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{want[3]})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	at := -1
	for _, id := range want {
		j := strings.Index(out.String(), id)
		if j <= at {
			t.Fatalf("trace does not list %v in order:\n%s", want, out.String())
		}
		at = j
	}
}

// A tool call whose hook saved nothing (here a shmem read, skipped as
// shmem_query) is walked past: the call after it, and the reply, link to
// the nearest captured message instead of to an id no fact carries.
func TestMessageFields_SkipsUncapturedToolCalls(t *testing.T) {
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	writeTreeTranscript(t, tp,
		tUser("u1", "", "what did we name the service?"),
		tToolUse("a1", "u1", "toolu_ls"),
		tResult("r1", "a1", "toolu_ls", "bin"),
		tToolUse("a2", "r1", "toolu_read"),
		tResult("r2", "a2", "toolu_read", "heron-tally"),
		tToolUse("a3", "r2", "toolu_cat"),
		tResult("r3", "a3", "toolu_cat", "ok"),
		tText("t1", "r3", "It is heron-tally."),
	)
	prev := skippedToolUses
	t.Cleanup(func() { skippedToolUses = prev })
	var asked string
	skippedToolUses = func(sid string) map[string]bool {
		asked = sid
		return map[string]bool{"toolu_read": true}
	}
	got := messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"session_id": "S", "transcript_path": tp, "tool_use_id": "toolu_cat"}), nil)
	if got[types.MetaParentMessageID] != "a1" {
		t.Errorf("call after a skipped call: parent = %q, want a1", got[types.MetaParentMessageID])
	}
	if asked != "S" {
		t.Errorf("skipped calls looked up for session %q, want S", asked)
	}
	// Without the skip recorded, the parent is the read call itself.
	skippedToolUses = func(string) map[string]bool { return nil }
	got = messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"session_id": "S", "transcript_path": tp, "tool_use_id": "toolu_cat"}), nil)
	if got[types.MetaParentMessageID] != "a2" {
		t.Errorf("no skips known: parent = %q, want a2", got[types.MetaParentMessageID])
	}
}

// End to end: the skip comes from the store's hook_runs, and a
// dup_message skip (a fact from that message exists) is not walked past.
func TestSkippedToolUses_FromUsageLog(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := t.TempDir()
	if got := usage.SkippedToolUses(dir, "S"); got != nil {
		t.Errorf("no store: %v", got)
	}
	st, err := store.Open(filepath.Join(dir, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	d, err := usage.OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []usage.HookRun{
		{SessionID: "S", Event: "PostToolUse", ToolUseID: "toolu_read", Outcome: usage.HookSkipped, SkipReason: "shmem_query"},
		{SessionID: "S", Event: "PostToolUse", ToolUseID: "toolu_dup", Outcome: usage.HookSkipped, SkipReason: "dup_message"},
		{SessionID: "S", Event: "PostToolUse", ToolUseID: "toolu_ls", Outcome: usage.HookSaved},
		// The hook registered twice: one run saves, the other skips.
		{SessionID: "S", Event: "PostToolUse", ToolUseID: "toolu_twice", Outcome: usage.HookSaved},
		{SessionID: "S", Event: "PostToolUse", ToolUseID: "toolu_twice", Outcome: usage.HookSkipped, SkipReason: "deferred"},
		{SessionID: "T", Event: "PostToolUse", ToolUseID: "toolu_other", Outcome: usage.HookSkipped, SkipReason: "short"},
	} {
		h.Time = time.Now()
		if err := d.InsertHookRun(h); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	got := usage.SkippedToolUses(dir, "S")
	if len(got) != 1 || !got["toolu_read"] {
		t.Errorf("SkippedToolUses(S) = %v, want only toolu_read", got)
	}
}

// Claude Code's real order: the prompt entry is written only after the
// UserPromptSubmit hook returns, and the transcript can trail PostToolUse.
// The prompt fact so has no message_id, and a tool fact may lack one too;
// the next facts still reach them, through parent_fact_id (by prompt hash
// and by tool-use id), so the whole turn traces back to the prompt.
func TestHookParentFactWhenTranscriptLags(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	prompt := "why does the limiter never clamp?"
	base := map[string]any{"session_id": "S", "cwd": cwd, "transcript_path": tp}
	with := func(kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	saved := func() string {
		t.Helper()
		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		runs, _ := d.RecentHookRuns(1)
		if len(runs) == 0 || runs[0].Outcome != usage.HookSaved {
			t.Fatalf("last hook run = %+v, want saved", runs)
		}
		return runs[0].FactID
	}

	// Prompt hook before its entry exists.
	writeTreeTranscript(t, tp)
	if err := runHookCmd(t, newHookUserMessageCmd(), with("prompt", prompt)); err != nil {
		t.Fatal(err)
	}
	promptFact := saved()
	// The first call's hook fires before its entry is written.
	writeTreeTranscript(t, tp, tUser("u1", "", prompt))
	if err := runHookCmd(t, newHookToolUseCmd(), with("tool_name", "Bash",
		"tool_input", map[string]any{"command": "grep -rn reset limiter.go"},
		"tool_response", map[string]any{"stdout": "limiter.go:42: bucket.Reset() on deploy"},
		"tool_use_id", "toolu_1")); err != nil {
		t.Fatal(err)
	}
	toolOne := saved()
	// By the second call, everything is written.
	writeTreeTranscript(t, tp, tUser("u1", "", prompt),
		tToolUse("a1", "u1", "toolu_1"), tResult("r1", "a1", "toolu_1", "limiter.go:42"),
		tToolUse("a2", "r1", "toolu_2"))
	if err := runHookCmd(t, newHookToolUseCmd(), with("tool_name", "Bash",
		"tool_input", map[string]any{"command": "sed -n 30,60p limiter.go"},
		"tool_response", map[string]any{"stdout": "func (b *bucket) Reset() { b.n = b.max }"},
		"tool_use_id", "toolu_2")); err != nil {
		t.Fatal(err)
	}
	toolTwo := saved()

	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, c := range []struct{ child, parent, what string }{
		{toolOne, promptFact, "first call -> prompt (by prompt hash)"},
		{toolTwo, toolOne, "second call -> first call (by tool-use id)"},
	} {
		got, err := s.Parent(types.FactID(c.child))
		if err != nil || string(got) != c.parent {
			t.Errorf("%s: Parent = %q, %v; want %q", c.what, got, err, c.parent)
		}
	}
	kids, err := s.Children(types.FactID(promptFact))
	if err != nil || len(kids) != 1 || string(kids[0]) != toolOne {
		t.Errorf("Children(prompt) = %v, %v; want [%s]", kids, err, toolOne)
	}
}

// A slash command's entries (the command, its caveat and output) and a
// turn of harness framing alone are never saved as prompts, so the prompt
// typed after them parents on the reply before them, not on them.
// After a rewind the abandoned turn stays in the file. A prompt whose
// entry is written parents on the point rewound to; one whose entry trails
// its hook is guessed from the leaf, the abandoned turn's end (documented
// on findPrompt).
func TestMessageFields_PromptAfterRewind(t *testing.T) {
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	abandoned := append(turnOne(),
		tUser("u2", "s1", "try the retry path"),
		tText("a5", "u2", "The retry path backs off correctly."),
		tSystem("s2", "a5"),
	)
	prompt := "check the deploy hook instead"
	cases := []struct {
		name, msg, parent string
		entries           []map[string]any
	}{
		{"entry written: parent is the point rewound to", "u3", "a4",
			append(append([]map[string]any{}, abandoned...), tUser("u3", "s1", prompt))},
		{"entry not written: parent guessed from the abandoned leaf", "", "a5", abandoned},
	}
	for _, c := range cases {
		writeTreeTranscript(t, tp, c.entries...)
		got := messageFields(msgHookPrompt, caller.ClaudeCode, payloadJSON(map[string]any{
			"transcript_path": tp, "prompt": prompt}), nil)
		if got[types.MetaMessageID] != c.msg || got[types.MetaParentMessageID] != c.parent {
			t.Errorf("%s: got message %q parent %q, want %q and %q",
				c.name, got[types.MetaMessageID], got[types.MetaParentMessageID], c.msg, c.parent)
		}
	}
}

func TestMessageFields_PromptAfterLocalCommand(t *testing.T) {
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	caveat := tUser("c1", "s1", "<local-command-caveat>Caveat: the messages below were generated by the user while running local commands.</local-command-caveat>")
	caveat["isMeta"] = true
	entries := append(turnOne(),
		caveat,
		tUser("c2", "c1", "<command-name>/cost</command-name>\n<command-message>cost</command-message>\n<command-args></command-args>"),
		tUser("c3", "c2", "<local-command-stdout>Total cost: $0.01</local-command-stdout>"),
		tUser("h1", "c3", "<task-notification>a background task finished</task-notification>"),
		tUser("u2", "h1", "and the retry path?"),
	)
	writeTreeTranscript(t, tp, entries...)
	got := messageFields(msgHookPrompt, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "prompt": "and the retry path?"}), nil)
	if got[types.MetaMessageID] != "u2" || got[types.MetaParentMessageID] != "a4" {
		t.Errorf("prompt after /cost: got message %q parent %q, want u2 and a4",
			got[types.MetaMessageID], got[types.MetaParentMessageID])
	}
}

func TestPromptCapturable(t *testing.T) {
	for text, want := range map[string]bool{
		"and the retry path?":                          true,
		"<system-reminder>x</system-reminder>\nfix it": true,
		"/cost":                              false,
		"<command-name>/cost</command-name>": false,
		"<command-message>review</command-message>\n<command-name>/review</command-name>": false,
		"<local-command-stdout>ok</local-command-stdout>":                                 false,
		"<task-notification>done</task-notification>":                                     false,
	} {
		if got := promptCapturable(text); got != want {
			t.Errorf("promptCapturable(%q) = %v, want %v", text, got, want)
		}
	}
}

// A compaction ends the chain at a compact_boundary entry (no parentUuid,
// a logicalParentUuid to the last entry before it), followed by the
// summary and the /compact command's entries. The first prompt after it
// parents on the reply before the compaction.
func TestMessageFields_PromptAfterCompaction(t *testing.T) {
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	boundary := map[string]any{"type": "system", "uuid": "cb", "parentUuid": nil,
		"logicalParentUuid": "s1", "subtype": "compact_boundary"}
	summary := tUser("sum", "cb", "This session is being continued from a previous conversation.")
	summary["isCompactSummary"] = true
	entries := append(turnOne(), boundary, summary,
		tUser("c1", "sum", "<command-name>/compact</command-name>\n<command-message>compact</command-message>"),
		tUser("c2", "c1", "<local-command-stdout>Compacted</local-command-stdout>"),
		tAttach("at9", "c2"),
		tUser("u2", "at9", "what have we been doing"),
	)
	writeTreeTranscript(t, tp, entries...)
	got := messageFields(msgHookPrompt, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "prompt": "what have we been doing"}), nil)
	if got[types.MetaMessageID] != "u2" || got[types.MetaParentMessageID] != "a4" {
		t.Errorf("prompt after /compact: got message %q parent %q, want u2 and a4",
			got[types.MetaMessageID], got[types.MetaParentMessageID])
	}
}

// Claude Code writes the reply entry after its Stop hook runs. The reply
// fact then carries a hash of its text and a parent from the transcript's
// last entry, and the next prompt, whose hook sees the reply's entry,
// links to the reply fact by that hash.
func TestHookReplyLinksWhenTranscriptLags(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	reply := "The limiter resets its bucket on every deploy, so the clamp never engages."
	base := map[string]any{"session_id": "S", "cwd": cwd, "transcript_path": tp}
	with := func(kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	saved := func() string {
		t.Helper()
		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		runs, _ := d.RecentHookRuns(1)
		if len(runs) == 0 || runs[0].Outcome != usage.HookSaved {
			t.Fatalf("last hook run = %+v, want saved", runs)
		}
		return runs[0].FactID
	}

	// The turn so far, without its final reply; the interim "Let me look."
	// must not be taken for it.
	full := turnOne()
	writeTreeTranscript(t, tp, full[:8]...)
	if err := runHookCmd(t, newHookToolUseCmd(), with("tool_name", "Bash",
		"tool_input", map[string]any{"command": "ls"}, "tool_response", map[string]any{"stdout": "limiter.go"},
		"tool_use_id", "toolu_agent")); err != nil {
		t.Fatal(err)
	}
	call := saved()
	if err := runHookCmd(t, newHookResponseCmd(), with("last_assistant_message", reply)); err != nil {
		t.Fatal(err)
	}
	replyFact := saved()
	// The reply is written; the next prompt's hook runs before its own entry is.
	writeTreeTranscript(t, tp, full...)
	if err := runHookCmd(t, newHookUserMessageCmd(), with("prompt", "and the retry path?")); err != nil {
		t.Fatal(err)
	}
	next := saved()

	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, c := range []struct{ child, parent, what string }{
		{replyFact, call, "reply -> last call (from the leaf)"},
		{next, replyFact, "next prompt -> reply (by reply hash)"},
	} {
		got, err := s.Parent(types.FactID(c.child))
		if err != nil || string(got) != c.parent {
			t.Errorf("%s: Parent = %q, %v; want %q", c.what, got, err, c.parent)
		}
	}
	if n, ok := s.Node(types.FactID(replyFact)); ok != nil || n == nil || n.MessageID != "" {
		t.Errorf("reply node = %+v, %v; want a row without a message id", n, ok)
	}
}

// A reply the Stop hook does not save (under 20 characters here) leaves
// the next prompt's parent uncaptured; the prompt links past it to the
// turn's last saved fact.
func TestHookPromptAfterUnsavedReply(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	base := map[string]any{"session_id": "S", "cwd": cwd, "transcript_path": tp}
	with := func(kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	lastRun := func() (string, string) {
		t.Helper()
		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		runs, _ := d.RecentHookRuns(1)
		if len(runs) == 0 {
			t.Fatal("no hook run")
		}
		return runs[0].Outcome, runs[0].FactID
	}

	turn := []map[string]any{
		tUser("u1", "", "rename the limiter package"),
		tToolUse("a1", "u1", "toolu_1"), tResult("r1", "a1", "toolu_1", "renamed"),
	}
	writeTreeTranscript(t, tp, turn...)
	if err := runHookCmd(t, newHookToolUseCmd(), with("tool_name", "Bash",
		"tool_input", map[string]any{"command": "git mv limiter ratelimit"},
		"tool_response", map[string]any{"stdout": "renamed limiter to ratelimit"},
		"tool_use_id", "toolu_1")); err != nil {
		t.Fatal(err)
	}
	_, call := lastRun()
	if err := runHookCmd(t, newHookResponseCmd(), with("last_assistant_message", "Done.")); err != nil {
		t.Fatal(err)
	}
	if outcome, _ := lastRun(); outcome != usage.HookSkipped {
		t.Fatalf("short reply: outcome %q, want skipped", outcome)
	}
	writeTreeTranscript(t, tp, append(turn, tText("a2", "r1", "Done."))...)
	if err := runHookCmd(t, newHookUserMessageCmd(), with("prompt", "now update the imports")); err != nil {
		t.Fatal(err)
	}
	_, next := lastRun()

	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err := s.Parent(types.FactID(next)); err != nil || string(got) != call {
		t.Errorf("prompt after an unsaved reply: Parent = %q, %v; want the call %q", got, err, call)
	}
}

// In a transcript longer than both windows, a reply (whose entry Claude
// Code writes after Stop) and a call whose entry trails PostToolUse still
// take their parent from the leaf: the window holds their turn's prompt,
// so their entry is known not to be written yet.
func TestMessageFields_LeafInLongTranscript(t *testing.T) {
	oldTail, oldWide := transcriptTailBytes, transcriptWideBytes
	transcriptTailBytes, transcriptWideBytes = 4<<10, 8<<10
	t.Cleanup(func() { transcriptTailBytes, transcriptWideBytes = oldTail, oldWide })

	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	entries := []map[string]any{tUser("u0", "", "audit every handler")}
	parent := "u0"
	big := strings.Repeat("x", 1<<10)
	for i := 0; i < 32; i++ { // ~32 KB of an earlier turn
		a, r := "fa"+itoa(i), "fr"+itoa(i)
		entries = append(entries, tToolUse(a, parent, "toolu_f"+itoa(i)), tResult(r, a, "toolu_f"+itoa(i), big))
		parent = r
	}
	turn := turnOne()[:8]
	turn[0] = tUser("u1", parent, "why is the burst clamp failing?")
	writeTreeTranscript(t, tp, append(entries, turn...)...)
	if fi, _ := os.Stat(tp); fi.Size() <= transcriptWideBytes {
		t.Fatalf("transcript is %d bytes, not past the wide window", fi.Size())
	}
	got := messageFields(msgHookReply, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "last_assistant_message": "The limiter resets its bucket on every deploy."}), nil)
	if got[types.MetaMessageID] != "" || got[types.MetaParentMessageID] != "a3" {
		t.Errorf("reply: got %v, want no message id, parent a3", got)
	}
	got = messageFields(msgHookTool, caller.ClaudeCode, payloadJSON(map[string]any{
		"transcript_path": tp, "tool_use_id": "toolu_next"}), nil)
	if got[types.MetaMessageID] != "" || got[types.MetaParentMessageID] != "a3" {
		t.Errorf("call not yet written: got %v, want no message id, parent a3", got)
	}
}

// A call whose hook never ran (it failed, or was denied: no PostToolUse)
// leaves no fact; the reply after it links past it, to the turn's prompt.
func TestHookReplyAfterFailedCall(t *testing.T) {
	dbPath := usageHookEnv(t)
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	cwd := t.TempDir()
	tp := filepath.Join(t.TempDir(), "sess.jsonl")
	base := map[string]any{"session_id": "S", "cwd": cwd, "transcript_path": tp}
	with := func(kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	saved := func() string {
		t.Helper()
		d, err := usage.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		runs, _ := d.RecentHookRuns(1)
		if len(runs) == 0 || runs[0].Outcome != usage.HookSaved {
			t.Fatalf("last hook run = %+v, want saved", runs)
		}
		return runs[0].FactID
	}

	prompt := "rename the limiter package"
	writeTreeTranscript(t, tp, tSystem("s0", ""))
	if err := runHookCmd(t, newHookUserMessageCmd(), with("prompt", prompt)); err != nil {
		t.Fatal(err)
	}
	promptFact := saved()
	writeTreeTranscript(t, tp, tSystem("s0", ""), tUser("u1", "s0", prompt),
		tToolUse("a1", "u1", "toolu_1"), tResult("r1", "a1", "toolu_1", "permission denied"))
	if err := runHookCmd(t, newHookResponseCmd(), with("last_assistant_message",
		"The rename was refused, so the limiter package keeps its name for now.")); err != nil {
		t.Fatal(err)
	}
	replyFact := saved()

	s, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err := s.Parent(types.FactID(replyFact)); err != nil || string(got) != promptFact {
		t.Errorf("reply after a failed call: Parent = %q, %v; want the prompt %q", got, err, promptFact)
	}
}
