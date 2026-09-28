package cli

// Tests for the Codex CLI importer.
//
// All fixtures here are synthetic — this machine does not have Codex
// installed. The fixtures were modeled from the upstream protocol
// definitions verified at:
//   - codex-rs/protocol/src/protocol.rs   (RolloutItem)
//   - codex-rs/protocol/src/models.rs     (ResponseItem, ContentItem)
//   - codex-rs/rollout/src/recorder.rs    (RolloutLineRef wrapping)
// See cli/import_codex.go for the full reference notes.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// makeCodexSessionMeta builds a session_meta line with a given cwd. The id
// is set to "test-session" if uuid is empty.
func makeCodexSessionMeta(ts, cwd, uuid string) map[string]any {
	if uuid == "" {
		uuid = "test-session"
	}
	return map[string]any{
		"timestamp": ts,
		"type":      "session_meta",
		"payload": map[string]any{
			"id":             uuid,
			"timestamp":      ts,
			"cwd":            cwd,
			"originator":     "codex_cli_rs",
			"cli_version":    "test",
			"source":         "cli",
			"model_provider": "openai",
		},
	}
}

// makeCodexUserMessage builds a response_item Message line with role=user.
func makeCodexUserMessage(ts, text string) map[string]any {
	return map[string]any{
		"timestamp": ts,
		"type":      "response_item",
		"payload": map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": text},
			},
		},
	}
}

// makeCodexAssistantMessage builds a response_item Message line with
// role=assistant.
func makeCodexAssistantMessage(ts, text string) map[string]any {
	return map[string]any{
		"timestamp": ts,
		"type":      "response_item",
		"payload": map[string]any{
			"type": "message",
			"role": "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": text},
			},
		},
	}
}

// makeCodexFunctionCall builds a response_item FunctionCall line.
func makeCodexFunctionCall(ts, name, argsJSON string) map[string]any {
	return map[string]any{
		"timestamp": ts,
		"type":      "response_item",
		"payload": map[string]any{
			"type":      "function_call",
			"name":      name,
			"arguments": argsJSON,
			"call_id":   "call-" + name,
		},
	}
}

// makeCodexShellCall builds a response_item LocalShellCall line.
func makeCodexShellCall(ts string, command []string) map[string]any {
	return map[string]any{
		"timestamp": ts,
		"type":      "response_item",
		"payload": map[string]any{
			"type":    "local_shell_call",
			"call_id": "shell-1",
			"status":  "completed",
			"action": map[string]any{
				"type":    "exec",
				"command": command,
			},
		},
	}
}

func TestCodexHomeDir_FromEnv(t *testing.T) {
	t.Setenv("CODEX_HOME", "/custom/codex")
	got, err := codexHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got != "/custom/codex" {
		t.Errorf("expected /custom/codex, got %q", got)
	}
}

func TestCodexHomeDir_Default(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	got, err := codexHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(tmp, ".codex")
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

func TestDiscoverCodexSessions_DatePartitioned(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsDir := filepath.Join(tmpDir, "sessions")

	// Date-partitioned layout from upstream.
	day1 := filepath.Join(sessionsDir, "2026", "04", "01")
	day2 := filepath.Join(sessionsDir, "2026", "04", "15")
	os.MkdirAll(day1, 0700)
	os.MkdirAll(day2, 0700)

	writeJSONL(t, filepath.Join(day1, "rollout-2026-04-01T10-00-00-aaa.jsonl"),
		makeCodexSessionMeta("2026-04-01T10:00:00Z", "/tmp/p", "aaa"))
	writeJSONL(t, filepath.Join(day1, "rollout-2026-04-01T11-00-00-bbb.jsonl"),
		makeCodexSessionMeta("2026-04-01T11:00:00Z", "/tmp/p", "bbb"))
	writeJSONL(t, filepath.Join(day2, "rollout-2026-04-15T09-00-00-ccc.jsonl"),
		makeCodexSessionMeta("2026-04-15T09:00:00Z", "/tmp/p", "ccc"))

	// A non-rollout file should be ignored.
	os.WriteFile(filepath.Join(day1, "not-a-rollout.txt"), []byte("nope"), 0600)
	// A directory matching the prefix should be ignored.
	os.MkdirAll(filepath.Join(day1, "rollout-fake.jsonl"), 0700)

	sessions, err := discoverCodexSessions(sessionsDir, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 3 {
		t.Fatalf("expected 3 sessions, got %d", len(sessions))
	}

	// SessionID parsing: "rollout-...jsonl" → ts-uuid suffix
	for _, s := range sessions {
		if s.SessionID == "" {
			t.Errorf("empty session ID for %s", s.Path)
		}
		if !strings.HasPrefix(filepath.Base(s.Path), "rollout-") {
			t.Errorf("unexpected file picked up: %s", s.Path)
		}
	}
}

func TestDiscoverCodexSessions_SinceFilter(t *testing.T) {
	tmpDir := t.TempDir()
	sessionsDir := filepath.Join(tmpDir, "sessions", "2026", "01", "01")
	os.MkdirAll(sessionsDir, 0700)

	oldPath := filepath.Join(sessionsDir, "rollout-2025-01-01T10-00-00-old.jsonl")
	writeJSONL(t, oldPath, makeCodexSessionMeta("2025-01-01T10:00:00Z", "/tmp/p", "old"))
	oldTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	os.Chtimes(oldPath, oldTime, oldTime)

	newPath := filepath.Join(sessionsDir, "rollout-2026-04-01T10-00-00-new.jsonl")
	writeJSONL(t, newPath, makeCodexSessionMeta("2026-04-01T10:00:00Z", "/tmp/p", "new"))

	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sessions, err := discoverCodexSessions(filepath.Join(tmpDir, "sessions"), since)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}
	if !strings.Contains(sessions[0].Path, "new") {
		t.Errorf("expected new session, got %s", sessions[0].Path)
	}
}

func TestDiscoverCodexSessions_MissingDir(t *testing.T) {
	// Should not error when the sessions dir doesn't exist (fresh user).
	sessions, err := discoverCodexSessions(filepath.Join(t.TempDir(), "no-such-dir"), time.Time{})
	if err != nil {
		t.Fatalf("expected nil error for missing dir, got %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions for missing dir, got %d", len(sessions))
	}
}

func TestParseCodexSession_UserAndAssistant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexSessionMeta("2026-03-01T10:00:00Z", "/Users/me/repos/myapp", "uuid-1"),
		makeCodexUserMessage("2026-03-01T10:00:01Z", "What is the architecture of this project?"),
		makeCodexAssistantMessage("2026-03-01T10:00:05Z", "The project uses a multi-index retrieval architecture with SQLite storage."),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts, got %d", len(facts))
	}

	if facts[0].Source != types.SourceUser {
		t.Errorf("expected user source, got %s", facts[0].Source)
	}
	if !strings.Contains(facts[0].Content, "architecture") {
		t.Errorf("expected user content, got %q", facts[0].Content)
	}
	if facts[0].CallerAgent != "codex" {
		t.Errorf("expected caller_agent=codex, got %q", facts[0].CallerAgent)
	}
	if facts[0].Metadata["imported_from"] != "codex" {
		t.Errorf("expected imported_from=codex, got %q", facts[0].Metadata["imported_from"])
	}
	if facts[0].Metadata["session_id"] != "uuid-1" {
		t.Errorf("expected session_id metadata, got %q", facts[0].Metadata["session_id"])
	}

	if facts[1].Source != types.SourceLLM {
		t.Errorf("expected llm source, got %s", facts[1].Source)
	}
	if !strings.Contains(facts[1].Content, "multi-index") {
		t.Errorf("expected assistant content, got %q", facts[1].Content)
	}

	expected := time.Date(2026, 3, 1, 10, 0, 1, 0, time.UTC)
	if !facts[0].Timestamp.Equal(expected) {
		t.Errorf("expected timestamp %v, got %v", expected, facts[0].Timestamp)
	}
}

func TestParseCodexSession_SkipsNonResponseItems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexSessionMeta("2026-03-01T10:00:00Z", "/tmp/p", "uuid-1"),
		map[string]any{
			"timestamp": "2026-03-01T10:00:01Z",
			"type":      "turn_context",
			"payload":   map[string]any{"foo": "bar"},
		},
		map[string]any{
			"timestamp": "2026-03-01T10:00:02Z",
			"type":      "event_msg",
			"payload":   map[string]any{"foo": "bar"},
		},
		map[string]any{
			"timestamp": "2026-03-01T10:00:03Z",
			"type":      "compacted",
			"payload":   map[string]any{"message": "history compacted"},
		},
		makeCodexUserMessage("2026-03-01T10:00:04Z", "this is the only real message in this session"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	if facts[0].Source != types.SourceUser {
		t.Errorf("expected user source, got %s", facts[0].Source)
	}
}

func TestParseCodexSession_SkipsReasoning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		map[string]any{
			"timestamp": "2026-03-01T10:00:00Z",
			"type":      "response_item",
			"payload": map[string]any{
				"type":              "reasoning",
				"id":                "r-1",
				"summary":           []map[string]any{},
				"encrypted_content": "internal reasoning here",
			},
		},
		makeCodexAssistantMessage("2026-03-01T10:00:01Z", "this is the visible response that is long enough"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (reasoning skipped), got %d", len(facts))
	}
	if strings.Contains(facts[0].Content, "internal reasoning") {
		t.Error("reasoning content should not appear in facts")
	}
}

func TestParseCodexSession_SkipsSystemAndShortContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		map[string]any{
			"timestamp": "2026-03-01T10:00:00Z",
			"type":      "response_item",
			"payload": map[string]any{
				"type": "message",
				"role": "system",
				"content": []map[string]any{
					{"type": "input_text", "text": "You are a helpful assistant. Follow these instructions carefully."},
				},
			},
		},
		makeCodexUserMessage("2026-03-01T10:00:01Z", "hi"),      // <10 chars
		makeCodexAssistantMessage("2026-03-01T10:00:02Z", "ok"), // <20 chars
		makeCodexUserMessage("2026-03-01T10:00:03Z", "this message is long enough to be saved"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d (got: %+v)", len(facts), factContents(facts))
	}
	if facts[0].Source != types.SourceUser {
		t.Errorf("expected user source, got %s", facts[0].Source)
	}
}

// TestParseCodexSession_SkipsInjectedFraming verifies that Codex CLI's
// injected agent-framing user messages (AGENTS.md content,
// <environment_context>, etc.) are NOT stored as SourceUser facts.
// Regression test for the importer-verify-2026-06-01 finding #2 polluting
// --source user retrieval.
func TestParseCodexSession_SkipsInjectedFraming(t *testing.T) {
	envCtx := "<environment_context>\n  <cwd>/Users/me/repos/myapp</cwd>\n  <shell>bash</shell>\n</environment_context>"
	agentsMD := "# AGENTS.md instructions for /Users/me/repos/myapp\n\nThis project uses Go modules. Run go test ./... before committing."
	instructions := "<INSTRUCTIONS>\nYou are a helpful coding agent.\n</INSTRUCTIONS>"
	sysReminder := "<system-reminder>\nThe date has changed. Today is 2026-06-01.\n</system-reminder>"

	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexSessionMeta("2026-03-01T10:00:00Z", "/Users/me/repos/myapp", "uuid-1"),
		// All four framing variants should be dropped (synthetic user messages).
		makeCodexUserMessage("2026-03-01T10:00:01Z", envCtx),
		makeCodexUserMessage("2026-03-01T10:00:02Z", agentsMD),
		makeCodexUserMessage("2026-03-01T10:00:03Z", instructions),
		makeCodexUserMessage("2026-03-01T10:00:04Z", sysReminder),
		// Normal user turn that follows — must be preserved as SourceUser.
		makeCodexUserMessage("2026-03-01T10:00:05Z", "please refactor the auth module"),
		// Assistant turn — must be preserved as SourceLLM.
		makeCodexAssistantMessage("2026-03-01T10:00:06Z", "sure, I'll look at internal/auth and propose a plan"),
		// Tool call — must be preserved as SourceTool.
		makeCodexFunctionCall("2026-03-01T10:00:07Z", "read_file",
			`{"path":"/Users/me/repos/myapp/internal/auth/login.go"}`),
		// A later user turn that *quotes* the marker mid-sentence must NOT be
		// suppressed — the check is prefix-only.
		makeCodexUserMessage("2026-03-01T10:00:08Z",
			"why did the model emit <environment_context> in its output?"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}

	if len(facts) != 4 {
		t.Fatalf("expected 4 facts (1 real user + 1 assistant + 1 tool + 1 quoting-user), got %d: %+v",
			len(facts), factContents(facts))
	}

	// First: the real user request.
	if facts[0].Source != types.SourceUser {
		t.Errorf("fact[0]: expected SourceUser, got %s", facts[0].Source)
	}
	if !strings.Contains(facts[0].Content, "refactor the auth module") {
		t.Errorf("fact[0]: expected the real user prompt, got %q", facts[0].Content)
	}

	// Second: the assistant reply.
	if facts[1].Source != types.SourceLLM {
		t.Errorf("fact[1]: expected SourceLLM, got %s", facts[1].Source)
	}

	// Third: the function call.
	if facts[2].Source != types.SourceTool {
		t.Errorf("fact[2]: expected SourceTool, got %s", facts[2].Source)
	}

	// Fourth: user message that quotes the marker mid-sentence — kept.
	if facts[3].Source != types.SourceUser {
		t.Errorf("fact[3]: expected SourceUser (mid-sentence quote), got %s", facts[3].Source)
	}
	if !strings.Contains(facts[3].Content, "why did the model emit") {
		t.Errorf("fact[3]: expected the quoting user prompt, got %q", facts[3].Content)
	}

	// Defensive: none of the framing-marker leading content should appear as a
	// fact. (Catches accidental fall-through from a future regression where
	// the helper is removed.)
	for _, f := range facts {
		if strings.HasPrefix(strings.TrimSpace(f.Content), "<environment_context>") ||
			strings.HasPrefix(strings.TrimSpace(f.Content), "# AGENTS.md") ||
			strings.HasPrefix(strings.TrimSpace(f.Content), "<INSTRUCTIONS>") ||
			strings.HasPrefix(strings.TrimSpace(f.Content), "<system-reminder>") {
			t.Errorf("injected framing leaked into facts: source=%s content[:80]=%q",
				f.Source, truncate(f.Content, 80))
		}
	}
}

// TestIsCodexInjectedFraming exercises the prefix-based marker detector
// directly, including marker variants with attributes (<tag foo="bar">) and
// negative cases (mid-sentence quotes, normal prose).
func TestIsCodexInjectedFraming(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"environment_context bare", "<environment_context>\n  <cwd>/x</cwd>\n</environment_context>", true},
		{"environment_context with attrs", "<environment_context version=\"1\">\n</environment_context>", true},
		{"system-reminder bare", "<system-reminder>\nThe date is 2026-06-01.\n</system-reminder>", true},
		{"system-reminder with attrs", "<system-reminder priority=\"high\">x</system-reminder>", true},
		{"INSTRUCTIONS bare", "<INSTRUCTIONS>do this</INSTRUCTIONS>", true},
		{"AGENTS.md prelude", "# AGENTS.md instructions for /repo", true},
		{"plain user prompt", "please refactor the auth module", false},
		{"mid-sentence quote", "the agent emitted <environment_context> in its output", false},
		{"AGENTS.md mid-sentence", "I edited AGENTS.md last week", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := isCodexInjectedFraming(c.content)
			if got != c.want {
				t.Errorf("isCodexInjectedFraming(%q) = %v, want %v", c.content, got, c.want)
			}
		})
	}
}

// truncate is a tiny test helper: returns s, or s[:n]+"..." if longer.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func TestParseCodexSession_FunctionCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexFunctionCall("2026-03-01T10:00:00Z", "read_file",
			`{"path":"/Users/me/repos/myapp/main.go"}`),
		makeCodexFunctionCall("2026-03-01T10:00:01Z", "x", "{}"), // too short
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d (got: %+v)", len(facts), factContents(facts))
	}
	if facts[0].Source != types.SourceTool {
		t.Errorf("expected tool source, got %s", facts[0].Source)
	}
	if !strings.HasPrefix(facts[0].Content, "[read_file] ") {
		t.Errorf("expected [read_file] prefix, got %q", facts[0].Content)
	}
}

func TestParseCodexSession_LocalShellCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexShellCall("2026-03-01T10:00:00Z", []string{"bash", "-lc", "go test ./..."}),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	if facts[0].Source != types.SourceTool {
		t.Errorf("expected tool source, got %s", facts[0].Source)
	}
	if !strings.Contains(facts[0].Content, "go test") {
		t.Errorf("expected command in content, got %q", facts[0].Content)
	}
	if !strings.HasPrefix(facts[0].Content, "[shell] ") {
		t.Errorf("expected [shell] prefix, got %q", facts[0].Content)
	}
}

func TestParseCodexSession_ImageOnlyMessageDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		map[string]any{
			"timestamp": "2026-03-01T10:00:00Z",
			"type":      "response_item",
			"payload": map[string]any{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_image", "image_url": "https://example.com/x.png"},
				},
			},
		},
	)

	matcher := &ignore.Matcher{}
	facts, err := parseCodexSession(path, "uuid-1", matcher)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 0 {
		t.Fatalf("expected 0 facts (image-only dropped), got %d", len(facts))
	}
}

func TestCodexProjectNameFromSession(t *testing.T) {
	tmpDir := t.TempDir()

	// Make a fake repo at /tmp/<random>/repos/myapp by stubbing its base name
	// directly — codexProjectNameFromSession uses filepath.Base(cwd) after
	// resolveRepoRoot, so for a non-worktree cwd it just returns the lowercase
	// basename.
	tests := []struct {
		name string
		cwd  string
		want string
	}{
		{"normal repo", "/Users/me/repos/myapp", "myapp"},
		{"uppercase", "/Users/me/repos/MyApp", "myapp"},
		{"empty cwd", "", "default"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(tmpDir, fmt.Sprintf("rollout-%s.jsonl", tt.name))
			records := []any{}
			if tt.cwd != "" {
				records = append(records, makeCodexSessionMeta("2026-03-01T10:00:00Z", tt.cwd, "uuid"))
			}
			records = append(records, makeCodexUserMessage("2026-03-01T10:00:01Z", "hello world from test"))
			writeJSONL(t, path, records...)

			got := codexProjectNameFromSession(path)
			if got != tt.want {
				t.Errorf("codexProjectNameFromSession(cwd=%q) = %q, want %q", tt.cwd, got, tt.want)
			}
		})
	}
}

func TestCodexProjectNameFromSession_ShmemWorktree(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexSessionMeta("2026-03-01T10:00:00Z",
			"/Users/alice/repos/shmem/.claude/worktrees/feature-x", "uuid"),
		makeCodexUserMessage("2026-03-01T10:00:01Z", "hello world from test"),
	)

	got := codexProjectNameFromSession(path)
	if got != "shmem" {
		t.Errorf("expected 'shmem' for shmem worktree cwd, got %q", got)
	}
}

func TestCodexProjectNameFromSession_GitWorktree(t *testing.T) {
	tmpDir := t.TempDir()

	mainRepo := filepath.Join(tmpDir, "repos", "myapp")
	os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "feat"), 0700)

	worktreeDir := filepath.Join(tmpDir, "wt", "feat")
	os.MkdirAll(worktreeDir, 0700)
	gitFile := fmt.Sprintf("gitdir: %s/.git/worktrees/feat\n", mainRepo)
	os.WriteFile(filepath.Join(worktreeDir, ".git"), []byte(gitFile), 0600)

	path := filepath.Join(tmpDir, "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexSessionMeta("2026-03-01T10:00:00Z", worktreeDir, "uuid"),
		makeCodexUserMessage("2026-03-01T10:00:01Z", "hello world from test"),
	)

	got := codexProjectNameFromSession(path)
	if got != "myapp" {
		t.Errorf("expected 'myapp' for git worktree, got %q", got)
	}
}

func TestReadCwdFromCodexSession_Missing(t *testing.T) {
	// File with no session_meta → empty cwd.
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeJSONL(t, path,
		makeCodexUserMessage("2026-03-01T10:00:00Z", "no meta line here"),
	)
	if cwd := readCwdFromCodexSession(path); cwd != "" {
		t.Errorf("expected empty cwd, got %q", cwd)
	}
}

func TestRunImportCodex_DryRun(t *testing.T) {
	// Set up a fake CODEX_HOME with one rollout, point HOME at a tmp dir
	// for project storage, and run dry-run.
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)

	shmemHome := t.TempDir()
	t.Setenv("HOME", shmemHome)

	day := filepath.Join(codexHome, "sessions", "2026", "04", "01")
	os.MkdirAll(day, 0700)
	rollout := filepath.Join(day, "rollout-2026-04-01T10-00-00-uuid.jsonl")
	writeJSONL(t, rollout,
		makeCodexSessionMeta("2026-04-01T10:00:00Z", "/Users/me/repos/dryrunapp", "uuid"),
		makeCodexUserMessage("2026-04-01T10:00:01Z", "hello from dry-run test fixture"),
		makeCodexAssistantMessage("2026-04-01T10:00:02Z", "this is a sufficiently long assistant response"),
	)

	// Dry run with explicit target project so we don't depend on the
	// derived-name path under a fresh shmem home.
	if err := runImportCodex(time.Time{}, true, "dryruntarget"); err != nil {
		t.Fatalf("runImportCodex dry-run: %v", err)
	}

	// Project should NOT have been created on dry-run.
	projDir := filepath.Join(shmemHome, ".shmem", "projects", "dryruntarget")
	if _, err := os.Stat(projDir); err == nil {
		t.Errorf("project dir should not exist after dry-run: %s", projDir)
	}
}

func TestRunImportCodex_EndToEnd(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)

	shmemHome := t.TempDir()
	t.Setenv("HOME", shmemHome)

	day := filepath.Join(codexHome, "sessions", "2026", "04", "01")
	os.MkdirAll(day, 0700)
	rollout := filepath.Join(day, "rollout-2026-04-01T10-00-00-uuid.jsonl")
	writeJSONL(t, rollout,
		makeCodexSessionMeta("2026-04-01T10:00:00Z", "/Users/me/repos/e2eapp", "uuid"),
		makeCodexUserMessage("2026-04-01T10:00:01Z", "first user message in end-to-end test"),
		makeCodexAssistantMessage("2026-04-01T10:00:02Z", "first assistant response in end-to-end test"),
	)

	if err := runImportCodex(time.Time{}, false, "e2etarget"); err != nil {
		t.Fatalf("runImportCodex: %v", err)
	}

	// Verify the unified DB has the expected facts, tagged with project=e2etarget.
	unifiedDir := filepath.Join(shmemHome, ".shmem", "db")
	memDB, err := db.Open(unifiedDir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open unified db: %v", err)
	}
	defer memDB.Close()

	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 imported facts, got %d", len(all))
	}
	for _, f := range all {
		if f.Project != "e2etarget" {
			t.Errorf("expected Project=e2etarget, got %q", f.Project)
		}
	}

	// Re-import — should produce zero new facts (full dedup).
	if err := runImportCodex(time.Time{}, false, "e2etarget"); err != nil {
		t.Fatalf("runImportCodex re-import: %v", err)
	}
	memDB2, err := db.Open(unifiedDir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB2.Close()
	all2, err := memDB2.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all2) != 2 {
		t.Errorf("expected dedup to keep fact count at 2, got %d", len(all2))
	}
}

// factContents returns just the content strings of facts — handy for
// debugging assertion failures in tests.
func factContents(facts []types.Fact) []string {
	out := make([]string, 0, len(facts))
	for _, f := range facts {
		out = append(out, f.Content)
	}
	return out
}

// Sanity check: our makeCodex* helpers serialize as expected. This guards
// against silently breaking test fixtures.
func TestCodexFixturesRoundTrip(t *testing.T) {
	rec := makeCodexSessionMeta("2026-04-01T10:00:00Z", "/x", "uuid")
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var line codexRolloutLine
	if err := json.Unmarshal(b, &line); err != nil {
		t.Fatal(err)
	}
	if line.Type != "session_meta" {
		t.Errorf("expected type=session_meta, got %q", line.Type)
	}
	var meta codexSessionMeta
	if err := json.Unmarshal(line.Payload, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Cwd != "/x" {
		t.Errorf("expected cwd=/x, got %q", meta.Cwd)
	}
}

// TestRunImportCodex_MissingDir_ExplicitMessage covers the empty-state
// parity with Cursor: when $CODEX_HOME/sessions doesn't exist, the
// importer should print an explicit "no Codex data at <path>; run codex
// once or set $CODEX_HOME" message — not the bare "Nothing to import."
// surfaced by the 2026-06-02 importer end-to-end verify.
func TestRunImportCodex_MissingDir_ExplicitMessage(t *testing.T) {
	// Point CODEX_HOME at a temp dir that has no sessions/ subdir.
	tmpHome := t.TempDir()
	t.Setenv("CODEX_HOME", tmpHome)
	// Don't pollute the maintainer's ~/.shmem.
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "shmem"))

	// Redirect stderr to capture the importer's output.
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	// Read until EOF in a goroutine — the importer prints multiple lines,
	// so a single Read(buf) call races the producer and can miss the very
	// line we're asserting on.
	done := make(chan string, 1)
	go func() {
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				sb.Write(buf[:n])
			}
			if err != nil {
				done <- sb.String()
				return
			}
		}
	}()

	runErr := runImportCodex(time.Time{}, false, "")

	w.Close()
	os.Stderr = origStderr
	out := <-done

	if runErr != nil {
		t.Fatalf("expected nil error for missing dir (graceful empty), got %v", runErr)
	}
	wantPath := filepath.Join(tmpHome, "sessions")
	if !strings.Contains(out, "No Codex CLI data found at "+wantPath) {
		t.Errorf("expected explicit \"No Codex CLI data found at <path>\" message, got:\n%s", out)
	}
	if !strings.Contains(out, "Run `codex` at least once or set $CODEX_HOME") {
		t.Errorf("expected actionable hint in empty-state message, got:\n%s", out)
	}
}
