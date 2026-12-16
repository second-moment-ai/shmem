package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// askResult is an AskUserQuestion result as Claude Code writes it: the
// questions as asked, the chosen label per question, and the user's notes.
func askResult() map[string]any {
	return map[string]any{
		"questions": []any{
			map[string]any{"question": "Should we dig into the flaky test?", "header": "Flaky test",
				"options": []any{map[string]any{"label": "Fix it now"}, map[string]any{"label": "Just curious, drop it"}}},
			map[string]any{"question": "Which storage backend?", "header": "Backend",
				"options": []any{map[string]any{"label": "SQLite (Recommended)"}, map[string]any{"label": "Postgres"}}},
		},
		"answers": map[string]any{
			"Which storage backend?":             "SQLite (Recommended)",
			"Should we dig into the flaky test?": "Just curious, drop it",
		},
		"annotations": map[string]any{
			"Which storage backend?": map[string]any{"notes": "keep it embedded"},
		},
	}
}

const askAnswersText = "Q: Should we dig into the flaky test?\nA: Just curious, drop it\n\n" +
	"Q: Which storage backend?\nA: SQLite (Recommended)\nNotes: keep it embedded"

func TestFormatAskUserQuestionAnswers(t *testing.T) {
	raw, _ := json.Marshal(askResult())
	if got := formatAskUserQuestionAnswers(raw); got != askAnswersText {
		t.Errorf("got\n%s\nwant\n%s", got, askAnswersText)
	}

	for name, in := range map[string]string{
		"empty":            ``,
		"declined":         `"The user declined to answer"`,
		"no answers":       `{"questions":[{"question":"Q?"}],"answers":{}}`,
		"other tool shape": `{"stdout":"ok","stderr":""}`,
	} {
		if got := formatAskUserQuestionAnswers(json.RawMessage(in)); got != "" {
			t.Errorf("%s: got %q, want empty", name, got)
		}
	}
}

// askCallRecord is the assistant entry calling AskUserQuestion.
func askCallRecord(id, ts string) map[string]any {
	return map[string]any{
		"type": "assistant", "timestamp": ts,
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": "AskUserQuestion",
				"input": map[string]any{"questions": askResult()["questions"]}},
		}},
	}
}

// toolResultRecord is the user entry carrying a tool's result.
func toolResultRecord(id, ts string, result any) map[string]any {
	return map[string]any{
		"type": "user", "timestamp": ts,
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": "The user answered: ..."},
		}},
		"toolUseResult": result,
	}
}

// The user's picks in an AskUserQuestion prompt import as a user fact
// with the questions; a declined prompt and other tools' results do not.
func TestParseClaudeSession_AskUserQuestionAnswers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		askCallRecord("toolu_ask", "2026-03-01T10:00:00.000Z"),
		toolResultRecord("toolu_ask", "2026-03-01T10:00:30.000Z", askResult()),
		askCallRecord("toolu_declined", "2026-03-01T10:01:00.000Z"),
		toolResultRecord("toolu_declined", "2026-03-01T10:01:30.000Z", "User rejected tool use"),
		// Another tool's result shaped like an answer is still not one.
		toolResultRecord("toolu_bash", "2026-03-01T10:02:00.000Z", askResult()),
	)

	facts, err := parseClaudeSession(path, "test-session", &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	var user []types.Fact
	for _, f := range facts {
		if f.Source == types.SourceUser {
			user = append(user, f)
		}
	}
	if len(user) != 1 {
		t.Fatalf("got %d user facts, want 1: %+v", len(user), facts)
	}
	f := user[0]
	if f.Content != askAnswersText {
		t.Errorf("content =\n%s\nwant\n%s", f.Content, askAnswersText)
	}
	if f.Metadata["session_id"] != "test-session" || f.Metadata["imported_from"] != "claude" || f.CallerAgent != "claude-code" ||
		f.Metadata["capture"] != askUserQuestionCapture || f.Metadata["shmem_capture"] != askUserQuestionCapture {
		t.Errorf("fact = %+v", f)
	}
	if f.Timestamp.Format("15:04:05") != "10:00:30" {
		t.Errorf("timestamp = %v, want the answer's", f.Timestamp)
	}
}

// .shmemignore applies to an imported answer like any user turn.
func TestParseClaudeSession_AskUserQuestionShmemignore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		askCallRecord("toolu_ask", "2026-03-01T10:00:00.000Z"),
		toolResultRecord("toolu_ask", "2026-03-01T10:00:30.000Z", askResult()),
	)
	matcher, err := ignore.Parse([]string{"d/flaky test/"})
	if err != nil {
		t.Fatal(err)
	}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range facts {
		if f.Source == types.SourceUser {
			t.Errorf("dropped answer imported: %q", f.Content)
		}
	}
}

// askHookEnv points hook captures at a fresh store and returns its path.
func askHookEnv(t *testing.T) string {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "store")
	t.Setenv("SHMEM_TREE_PATH", storePath)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_INCOGNITO", "")
	t.Setenv(hookDedupDisableEnv, "off")
	// The hook as Claude Code runs it: it records the tool_use_id only
	// for Claude Code, and the replay check keys on it. Set it so the
	// test doesn't depend on running inside an agent.
	t.Setenv("SHMEM_CALLER_AGENT", caller.ClaudeCode)
	recordSpawns(t)
	return storePath
}

func runAskHook(t *testing.T, toolUseID string, result any) {
	t.Helper()
	err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
		"tool_name":     "AskUserQuestion",
		"tool_input":    map[string]any{"questions": askResult()["questions"]},
		"tool_response": result,
		"tool_use_id":   toolUseID,
		"session_id":    "sess-ask",
		"cwd":           t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func askStoredFacts(t *testing.T, storePath string) (*db.MemoryDB, []types.Fact) {
	t.Helper()
	memDB, err := db.Open(storePath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	facts, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	return memDB, facts
}

// The tool-use hook stores an AskUserQuestion answer as the user's words,
// marked as not typed, with the same text the importer produces, so
// importing the session afterwards finds it already stored. A replayed
// delivery of the same call stores nothing new.
func TestHookToolUse_AskUserQuestionIsUserFact(t *testing.T) {
	storePath := askHookEnv(t)
	runAskHook(t, "toolu_ask", askResult())
	runAskHook(t, "toolu_ask", askResult()) // replayed hook, no transcript to find the entry in

	memDB, facts := askStoredFacts(t, storePath)
	if len(facts) != 1 {
		t.Fatalf("got %d facts, want 1", len(facts))
	}
	f := facts[0]
	if f.Source != types.SourceUser || f.Content != askAnswersText {
		t.Errorf("fact = %s %q, want user %q", f.Source, f.Content, askAnswersText)
	}
	// Under both names of the key (phase 1 of capture's move to
	// shmem_capture).
	if f.Metadata["capture"] != askUserQuestionCapture || f.Metadata["shmem_capture"] != askUserQuestionCapture {
		t.Errorf("capture, shmem_capture = %q, %q, want %q", f.Metadata["capture"], f.Metadata["shmem_capture"], askUserQuestionCapture)
	}

	d, err := loadImportDedup(memDB)
	if err != nil {
		t.Fatal(err)
	}
	imported := types.Fact{Content: askAnswersText, Source: types.SourceUser, Timestamp: f.Timestamp,
		Metadata: map[string]string{"imported_from": "claude", "session_id": "sess-ask", "capture": askUserQuestionCapture}}
	if !d.seen(imported) {
		t.Error("importing the session would store the answer twice")
	}
}

// A short answer is kept: the hook's minimum length is for tool facts.
func TestHookToolUse_AskUserQuestionShortAnswerKept(t *testing.T) {
	storePath := askHookEnv(t)
	runAskHook(t, "toolu_short", map[string]any{
		"questions": []any{map[string]any{"question": "Merge?"}},
		"answers":   map[string]any{"Merge?": "Yes"},
	})
	_, facts := askStoredFacts(t, storePath)
	if len(facts) != 1 || facts[0].Content != "Q: Merge?\nA: Yes" || facts[0].Source != types.SourceUser {
		t.Errorf("facts = %+v, want the short answer as a user fact", facts)
	}
}

// A declined prompt has no answer; the hook keeps it as a tool fact.
func TestHookToolUse_AskUserQuestionDeclinedStaysTool(t *testing.T) {
	p := hookToolUseInput{ToolName: "AskUserQuestion",
		ToolInput:    json.RawMessage(`{"questions":[{"question":"Which storage backend?"}]}`),
		ToolResponse: json.RawMessage(`"User rejected tool use"`)}
	if got := formatAskUserQuestionAnswers(p.ToolResponse); got != "" {
		t.Fatalf("declined prompt formatted as answer: %q", got)
	}
	if got := formatToolUseFact(p); !strings.HasPrefix(got, "[AskUserQuestion]") {
		t.Errorf("tool fact = %q", got)
	}
}
