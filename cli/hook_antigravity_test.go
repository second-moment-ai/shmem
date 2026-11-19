package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A transcript in the shape agy writes to
// brain/<id>/.system_generated/logs/transcript.jsonl: a USER_INPUT per
// prompt, PLANNER_RESPONSE steps that either call tools (no content) or
// carry prose, and tool and system steps in between.
const antigravityTranscript = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nList the files in this repo.\n</USER_REQUEST>\n<USER_SETTINGS_CHANGE>\nThe user changed setting Model Selection.\n</USER_SETTINGS_CHANGE>"}
{"step_index":1,"source":"SYSTEM","type":"CONVERSATION_HISTORY","status":"DONE"}
{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","thinking":"Listing.","tool_calls":[{"name":"list_dir","args":{}}]}
{"step_index":3,"source":"MODEL","type":"LIST_DIRECTORY","status":"DONE","content":"{\"name\":\"a.txt\"}"}
{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","thinking":"Summarizing.","content":"The directory contains a.txt and nothing else."}
{"step_index":5,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nUse Postgres, not SQLite, for the cache.\n</USER_REQUEST>"}
{"step_index":6,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Understood: switching the cache to Postgres."}
`

func TestReadAntigravityTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(antigravityTranscript), 0o600); err != nil {
		t.Fatal(err)
	}
	turns, err := readAntigravityTurns(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 2 {
		t.Fatalf("got %d turns, want 2: %+v", len(turns), turns)
	}
	want := []antigravityTurn{
		{step: 0, prompt: "List the files in this repo.", response: "The directory contains a.txt and nothing else.", complete: true},
		{step: 5, prompt: "Use Postgres, not SQLite, for the cache.", response: "Understood: switching the cache to Postgres.", complete: false},
	}
	for i := range want {
		if turns[i] != want[i] {
			t.Errorf("turn %d = %+v, want %+v", i, turns[i], want[i])
		}
	}
}

// runAntigravityStop runs the hook on a payload and returns every fact in
// the store.
func runAntigravityStop(t *testing.T, store string, payload hookAntigravityStopInput) []types.Fact {
	t.Helper()
	data, _ := json.Marshal(payload)
	stdin := os.Stdin
	r, w, _ := os.Pipe()
	_, _ = w.Write(data)
	w.Close()
	os.Stdin = r
	defer func() { os.Stdin = stdin }()

	cmd := newHookAntigravityStopCmd()
	cmd.Flags().String("caller-agent", "antigravity", "")
	cmd.SetOut(&bytes.Buffer{})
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

func antigravityHookSandbox(t *testing.T) (store, transcript string) {
	t.Helper()
	store = filepath.Join(t.TempDir(), "store")
	t.Setenv("SHMEM_DB_PATH", store)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_INCOGNITO", "")
	t.Setenv("SHMEM_SCAN", "off")
	transcript = filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte(antigravityTranscript), 0o600); err != nil {
		t.Fatal(err)
	}
	return store, transcript
}

// Each prompt is saved on the first Stop that sees it, each reply once its
// turn is over, and nothing again on a repeat Stop.
func TestHookAntigravityStop_SavesEachTurnOnce(t *testing.T) {
	store, transcript := antigravityHookSandbox(t)
	payload := hookAntigravityStopInput{
		ConversationID: "conv-1",
		Cwd:            t.TempDir(),
		TranscriptPath: transcript,
	}

	facts := runAntigravityStop(t, store, payload)
	if len(facts) != 3 {
		t.Fatalf("before idle: got %d facts, want the finished turn and the last prompt: %v", len(facts), contents(facts))
	}
	if strings.Contains(strings.Join(contents(facts), "\n"), "switching the cache") {
		t.Errorf("the last reply was saved before the turn ended: %v", contents(facts))
	}

	payload.FullyIdle = true
	facts = runAntigravityStop(t, store, payload)
	if len(facts) != 4 {
		t.Fatalf("after idle: got %d facts, want 4: %v", len(facts), contents(facts))
	}
	facts = runAntigravityStop(t, store, payload)
	if len(facts) != 4 {
		t.Fatalf("a repeat Stop saved again: %v", contents(facts))
	}

	got := strings.Join(contents(facts), "\n")
	for _, want := range []string{
		"List the files in this repo.",
		"The directory contains a.txt and nothing else.",
		"Use Postgres, not SQLite, for the cache.",
		"Understood: switching the cache to Postgres.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %v", want, contents(facts))
		}
	}
	if strings.Contains(got, "USER_REQUEST") || strings.Contains(got, "Model Selection") {
		t.Errorf("Antigravity's wrapper blocks leaked into memory: %v", contents(facts))
	}
	for _, f := range facts {
		if f.CallerAgent != "antigravity" || f.Metadata["session_id"] != "conv-1" {
			t.Errorf("fact %q: caller_agent=%q session_id=%q", f.Content, f.CallerAgent, f.Metadata["session_id"])
		}
	}
}

// Without a conversation id, progress is keyed on the transcript, so
// repeat Stops still save nothing twice.
func TestHookAntigravityStop_NoConversationIDStillSavesOnce(t *testing.T) {
	store, transcript := antigravityHookSandbox(t)
	payload := hookAntigravityStopInput{TranscriptPath: transcript, FullyIdle: true}
	runAntigravityStop(t, store, payload)
	if facts := runAntigravityStop(t, store, payload); len(facts) != 4 {
		t.Fatalf("got %d facts, want 4: %v", len(facts), contents(facts))
	}
}

// A prompt saved from the payload, when no transcript was readable, isn't
// saved again once the transcript is.
func TestHookAntigravityStop_FallbackPromptNotRepeated(t *testing.T) {
	store, transcript := antigravityHookSandbox(t)
	payload := hookAntigravityStopInput{
		ConversationID: "conv-2",
		TranscriptPath: filepath.Join(t.TempDir(), "missing.jsonl"),
		LastUserInput:  "List the files in this repo.",
	}
	runAntigravityStop(t, store, payload)
	if facts := runAntigravityStop(t, store, payload); len(facts) != 1 {
		t.Fatalf("fallback prompt saved %d times: %v", len(facts), contents(facts))
	}
	payload.TranscriptPath = transcript
	payload.FullyIdle = true
	facts := runAntigravityStop(t, store, payload)
	if len(facts) != 4 {
		t.Fatalf("got %d facts, want 4 (the fallback prompt once): %v", len(facts), contents(facts))
	}
}

// A transcript line too long to hold is skipped; the turns around it parse.
func TestReadAntigravityTurns_SkipsOversizeLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	huge := `{"type":"VIEW_FILE","content":"` + strings.Repeat("x", 5000) + `"}` + "\n"
	data := strings.Replace(antigravityTranscript, "\n", "\n"+huge, 1)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(path)
	defer f.Close()
	r := bufio.NewReaderSize(f, 16)
	var n, skipped int
	for {
		line, err := readJSONLLine(r, 1000)
		if err != nil {
			break
		}
		if line == nil {
			skipped++
			continue
		}
		n++
	}
	if skipped == 0 {
		t.Fatal("the oversize line was not skipped")
	}
	if n < 6 {
		t.Errorf("only %d lines survived around the oversize one", n)
	}
}

func contents(facts []types.Fact) []string {
	var out []string
	for _, f := range facts {
		out = append(out, f.Content)
	}
	return out
}

func TestMergeAntigravityHooks_KeepsOtherEntriesAndReplacesOwn(t *testing.T) {
	existing := map[string]any{
		"my-linter": map[string]any{"PostToolUse": []any{}},
		"shmem":     map[string]any{"Stop": []any{map[string]any{"command": "old"}}},
	}
	got := mergeAntigravityHooks(existing, "shmem", "antigravity")
	if _, ok := got["my-linter"]; !ok {
		t.Error("another tool's hook entry was dropped")
	}
	entry := got["shmem"].(map[string]any)
	stop := entry["Stop"].([]any)
	if len(stop) != 1 {
		t.Fatalf("want one Stop handler, got %v", stop)
	}
	h := stop[0].(map[string]any)
	if h["command"] != "shmem hook antigravity-stop --caller-agent antigravity" {
		t.Errorf("command = %q", h["command"])
	}
	// Antigravity's timeouts are seconds, not Gemini CLI's milliseconds.
	if h["timeout"] != 10 {
		t.Errorf("timeout = %v, want 10 (seconds)", h["timeout"])
	}
}

func TestInstall_WiresAntigravity(t *testing.T) {
	installSandbox(t)

	runInstallCaptured(t, installOpts{noImport: true, host: "agy"})

	dir := antigravityConfigDir()
	hooks := readJSONFile(t, filepath.Join(dir, "hooks.json"))
	if _, ok := hooks["shmem"]; !ok {
		t.Errorf("no shmem entry in hooks.json: %v", hooks)
	}
	entry := shmemServer(t, readJSONFile(t, filepath.Join(dir, "mcp_config.json")), "mcpServers")
	if env, _ := entry["env"].(map[string]any); !isShmemMCPCommand(entry["command"].(string)) || env["SHMEM_CALLER_AGENT"] != "antigravity" {
		t.Errorf("shmem MCP server not registered for Antigravity: %v", entry)
	}
	note, _ := os.ReadFile(filepath.Join(antigravityGeminiDir(), "AGENTS.md"))
	if !strings.Contains(string(note), "## Memory (shmem)") {
		t.Errorf("recall note missing from ~/.gemini/AGENTS.md:\n%s", note)
	}
	if !slices.Contains(detectConfiguredHosts(), "antigravity") {
		t.Errorf("status --json configured_hosts misses Antigravity: %v", detectConfiguredHosts())
	}
	// Antigravity never reads Gemini CLI's settings.json; don't create it.
	if _, err := os.Stat(filepath.Join(geminiConfigDir(), "settings.json")); err == nil {
		t.Error("wiring Antigravity wrote Gemini CLI's settings.json")
	}
}

// Antigravity's ~/.gemini directory alone must not pass for Gemini CLI.
func TestInstall_AntigravityDirIsNotGeminiCLI(t *testing.T) {
	installSandbox(t)
	if err := os.MkdirAll(filepath.Join(antigravityGeminiDir(), "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := runInstallCaptured(t, installOpts{noImport: true})
	if !strings.Contains(out, "Antigravity found") {
		t.Errorf("Antigravity not detected:\n%s", out)
	}
	if strings.Contains(out, "Gemini CLI") {
		t.Errorf("Antigravity's directory was taken for Gemini CLI:\n%s", out)
	}
}
