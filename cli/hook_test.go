package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatToolUse(t *testing.T) {
	tests := []struct {
		name   string
		tool   string
		input  map[string]any
		expect string
	}{
		{"read", "Read", map[string]any{"file_path": "/foo/bar.go"}, "[Read] /foo/bar.go"},
		{"edit", "Edit", map[string]any{"file_path": "/foo/bar.go"}, "[Edit] /foo/bar.go"},
		{"write", "Write", map[string]any{"file_path": "/foo/bar.go"}, "[Write] /foo/bar.go"},
		{"bash", "Bash", map[string]any{"command": "go test ./..."}, "[Bash] go test ./..."},
		{"grep", "Grep", map[string]any{"pattern": "TODO", "path": "/src"}, "[Grep] TODO in /src"},
		{"grep no path", "Grep", map[string]any{"pattern": "TODO"}, "[Grep] TODO in ."},
		{"glob", "Glob", map[string]any{"pattern": "**/*.go"}, "[Glob] **/*.go"},
		{"task", "Task", map[string]any{"description": "research", "subagent_type": "Explore"}, "[Task] research (Explore)"},
		{"websearch", "WebSearch", map[string]any{"query": "golang testing"}, "[WebSearch] golang testing"},
		{"webfetch", "WebFetch", map[string]any{"url": "https://example.com"}, "[WebFetch] https://example.com"},
		{"unknown", "FooTool", map[string]any{"x": "y"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, _ := json.Marshal(tt.input)
			got := formatToolUse(tt.tool, raw)
			if got != tt.expect {
				t.Errorf("formatToolUse(%q) = %q, want %q", tt.tool, got, tt.expect)
			}
		})
	}
}

// writeTranscript writes a JSONL transcript file from a list of entries.
func writeTranscript(t *testing.T, entries []map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	enc := json.NewEncoder(f)
	for _, e := range entries {
		enc.Encode(e)
	}
	f.Close()
	return path
}

// TestExtractResponseContent_Legacy tests the legacy path (no promptId).
func TestExtractResponseContent_Legacy(t *testing.T) {
	entries := []map[string]any{
		{"type": "user", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "hello"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Hi there! Let me help you."},
			{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/foo.go"}},
			{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/foo.go"}}, // duplicate
			{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": "go test"}},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Done!"},
		}}},
	}

	path := writeTranscript(t, entries)
	content, err := extractResponseContent(path)
	if err != nil {
		t.Fatalf("extractResponseContent: %v", err)
	}

	if !contains(content, "Hi there! Let me help you.") || !contains(content, "Done!") {
		t.Errorf("missing text content: %s", content)
	}
	if !contains(content, "[Read] /foo.go") {
		t.Errorf("missing Read tool context: %s", content)
	}
	if !contains(content, "[Bash] go test") {
		t.Errorf("missing Bash tool context: %s", content)
	}
	if count(content, "[Read] /foo.go") != 1 {
		t.Errorf("expected deduplicated Read, got multiple: %s", content)
	}
}

// TestExtractResponseContent_PromptID tests promptId-based extraction.
// In Claude Code transcripts, only "user" entries carry promptId.
// Assistant entries do NOT have promptId.
func TestExtractResponseContent_PromptID(t *testing.T) {
	entries := []map[string]any{
		// Turn 1: user entry with prompt-1, then assistant response
		{"type": "user", "promptId": "prompt-1", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "prev", "content": "previous result"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Response to first question."},
		}}},
		// Turn 2: user entry with prompt-2, then assistant with tool calls
		{"type": "user", "promptId": "prompt-2", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t0", "content": "start"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Let me investigate that."},
			{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/src/main.go"}},
		}}},
		{"type": "user", "promptId": "prompt-2", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "123", "content": "file contents here"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "I found the issue. Here's the fix."},
			{"type": "tool_use", "name": "Edit", "input": map[string]any{"file_path": "/src/main.go"}},
		}}},
		{"type": "user", "promptId": "prompt-2", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "456", "content": "edit applied"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Fixed! The bug was in the error handling."},
		}}},
	}

	path := writeTranscript(t, entries)
	content, err := extractResponseContent(path)
	if err != nil {
		t.Fatalf("extractResponseContent: %v", err)
	}

	// Should contain all assistant text from turn 2
	if !contains(content, "Let me investigate that.") {
		t.Errorf("missing first assistant text from current turn: %s", content)
	}
	if !contains(content, "I found the issue. Here's the fix.") {
		t.Errorf("missing second assistant text from current turn: %s", content)
	}
	if !contains(content, "Fixed! The bug was in the error handling.") {
		t.Errorf("missing third assistant text from current turn: %s", content)
	}

	// Should NOT contain text from turn 1
	if contains(content, "Response to first question") {
		t.Errorf("should not contain text from previous turn: %s", content)
	}

	// Should contain tool context
	if !contains(content, "[Read] /src/main.go") {
		t.Errorf("missing Read tool context: %s", content)
	}
	if !contains(content, "[Edit] /src/main.go") {
		t.Errorf("missing Edit tool context: %s", content)
	}
}

// TestExtractResponseContent_ToolResultsAreNotTurnBoundaries is the regression
// test for the core bug. In Claude Code transcripts:
//   - Only "user" entries have promptId
//   - Assistant entries do NOT have promptId
//   - tool_result entries are type=="user" with the same promptId
//
// The old code treated the last type=="user" as the turn boundary, which was
// almost always a tool_result, causing most assistant text to be lost.
func TestExtractResponseContent_ToolResultsAreNotTurnBoundaries(t *testing.T) {
	entries := []map[string]any{
		// Previous turn
		{"type": "user", "promptId": "prev-turn", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "p1", "content": "prev result"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Previous turn response."},
		}}},
		// Current turn: user prompt starts it, then agent does 3 tool calls
		{"type": "user", "promptId": "current-turn", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t0", "content": "trigger"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "I'll look into that."},
			{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": "git status"}},
		}}},
		{"type": "user", "promptId": "current-turn", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t1", "content": "On branch main"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": "go test ./..."}},
		}}},
		{"type": "user", "promptId": "current-turn", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t2", "content": "ok all tests pass"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/main.go"}},
		}}},
		{"type": "user", "promptId": "current-turn", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t3", "content": "package main..."},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "All tests pass and the code looks good. The fix is complete."},
		}}},
	}

	path := writeTranscript(t, entries)
	content, err := extractResponseContent(path)
	if err != nil {
		t.Fatalf("extractResponseContent: %v", err)
	}

	// Must capture ALL assistant text from current turn
	if !contains(content, "I'll look into that.") {
		t.Errorf("REGRESSION: missing early assistant text before tool results: %s", content)
	}
	if !contains(content, "All tests pass and the code looks good.") {
		t.Errorf("missing final assistant text: %s", content)
	}
	if contains(content, "Previous turn response.") {
		t.Errorf("should not contain text from previous turn: %s", content)
	}

	if !contains(content, "[Bash] git status") {
		t.Errorf("missing git status tool context: %s", content)
	}
	if !contains(content, "[Bash] go test") {
		t.Errorf("missing go test tool context: %s", content)
	}
	if !contains(content, "[Read] /main.go") {
		t.Errorf("missing Read tool context: %s", content)
	}
}

// TestExtractResponseContent_LastEntryIsToolResult tests the scenario where
// the transcript ends with a tool_result (common during active agentic loops).
func TestExtractResponseContent_LastEntryIsToolResult(t *testing.T) {
	entries := []map[string]any{
		{"type": "user", "promptId": "turn-1", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t0", "content": "start"},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Let me check that file."},
			{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/foo.go"}},
		}}},
		// Transcript ends with tool_result
		{"type": "user", "promptId": "turn-1", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t1", "content": "file content"},
		}}},
	}

	path := writeTranscript(t, entries)
	content, err := extractResponseContent(path)
	if err != nil {
		t.Fatalf("extractResponseContent: %v", err)
	}

	if !contains(content, "Let me check that file.") {
		t.Errorf("should capture assistant text even when transcript ends with tool_result: %s", content)
	}
}

// TestExtractResponseContent_RealWorldFormat tests with the exact format
// observed in a real Claude Code transcript: assistant entries have NO promptId,
// and there may be non-standard entry types (queue-operation, last-prompt).
func TestExtractResponseContent_RealWorldFormat(t *testing.T) {
	entries := []map[string]any{
		{"type": "queue-operation"},
		{"type": "user", "promptId": "abc-123", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "t0", "content": "result"},
		}}},
		// Assistant entries have NO promptId — this is the real format
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "Here is a thorough analysis of the security review."},
		}}},
		{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "text", "text": "No critical issues were found in the code changes."},
		}}},
		{"type": "last-prompt"},
	}

	path := writeTranscript(t, entries)
	content, err := extractResponseContent(path)
	if err != nil {
		t.Fatalf("extractResponseContent: %v", err)
	}

	if !contains(content, "thorough analysis") {
		t.Errorf("missing first assistant text: %s", content)
	}
	if !contains(content, "No critical issues") {
		t.Errorf("missing second assistant text: %s", content)
	}
}

func TestFormatToolUseFact(t *testing.T) {
	tests := []struct {
		name     string
		payload  hookToolUseInput
		contains []string
	}{
		{
			name: "bash command with response",
			payload: hookToolUseInput{
				ToolName:     "Bash",
				ToolInput:    json.RawMessage(`{"command":"git status"}`),
				ToolResponse: json.RawMessage(`"On branch main\nnothing to commit"`),
			},
			contains: []string{"[Bash] git status", "On branch main"},
		},
		{
			name: "read file",
			payload: hookToolUseInput{
				ToolName:     "Read",
				ToolInput:    json.RawMessage(`{"file_path":"/src/main.go"}`),
				ToolResponse: json.RawMessage(`"package main\n\nfunc main() {}"`),
			},
			contains: []string{"[Read] /src/main.go", "package main"},
		},
		{
			name: "edit file",
			payload: hookToolUseInput{
				ToolName:     "Edit",
				ToolInput:    json.RawMessage(`{"file_path":"/src/main.go"}`),
				ToolResponse: json.RawMessage(`"applied edit"`),
			},
			contains: []string{"[Edit] /src/main.go"},
		},
		{
			name: "grep search",
			payload: hookToolUseInput{
				ToolName:     "Grep",
				ToolInput:    json.RawMessage(`{"pattern":"TODO","path":"/src"}`),
				ToolResponse: json.RawMessage(`"src/main.go:42: // TODO fix this"`),
			},
			contains: []string{"[Grep] TODO in /src"},
		},
		{
			name: "mcp tool",
			payload: hookToolUseInput{
				ToolName:     "mcp__shmem__recall_memory",
				ToolInput:    json.RawMessage(`{"query":"redis caching"}`),
				ToolResponse: json.RawMessage(`"Found 3 facts about redis caching"`),
			},
			contains: []string{"[mcp__shmem__recall_memory]", "redis caching"},
		},
		{
			name: "agent spawn",
			payload: hookToolUseInput{
				ToolName:     "Agent",
				ToolInput:    json.RawMessage(`{"description":"explore codebase"}`),
				ToolResponse: json.RawMessage(`"Found 5 relevant files"`),
			},
			contains: []string{"[Agent] explore codebase"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatToolUseFact(tt.payload)
			for _, want := range tt.contains {
				if !contains(result, want) {
					t.Errorf("formatToolUseFact() missing %q in:\n%s", want, result)
				}
			}
		})
	}
}

// Pre-v0.2.5 this asserted the opposite — that responses were clipped to
// ~3000 chars. The clip destroyed long tool outputs at capture time with no
// way to recover. Now we preserve full content; storage is cheap.
func TestFormatToolUseFact_LargeResponse(t *testing.T) {
	large := strings.Repeat("x", 5000)
	payload := hookToolUseInput{
		ToolName:     "Read",
		ToolInput:    json.RawMessage(`{"file_path":"/big.go"}`),
		ToolResponse: json.RawMessage(`"` + large + `"`),
	}
	result := formatToolUseFact(payload)
	if !contains(result, large) {
		t.Errorf("formatToolUseFact() truncated a 5000-char response; result length=%d", len(result))
	}
}

func TestExtractResponseContent_NoTranscript(t *testing.T) {
	content, err := extractResponseContent("/nonexistent/path")
	if err == nil && content != "" {
		t.Errorf("expected empty content for missing file, got: %s", content)
	}
}

func TestExtractResponseContent_EmptyTranscript(t *testing.T) {
	path := writeTranscript(t, nil)
	content, err := extractResponseContent(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if content != "" {
		t.Errorf("expected empty content for empty transcript, got: %s", content)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func count(s, substr string) int {
	n := 0
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			n++
		}
	}
	return n
}

// A shmem read run by Bash is never captured, whether the binary is named
// bare or by path; other programs, including ones whose path contains
// "shmem", are.
func TestIsShmemQueryInvocation(t *testing.T) {
	for in, want := range map[string]bool{
		`[Bash] shmem ask "what did we decide?"`:          true,
		`shmem query pagination`:                          true,
		`[Bash] /usr/local/bin/shmem query "burst clamp"`: true,
		`[Bash] ./bin/shmem ask why`:                      true,
		`[Bash] ~/go/bin/shmem   ask why`:                 true,
		`[Bash] "/Applications/My Tools/shmem" query x`:   true,
		`[Bash] C:\tools\shmem.exe ask why`:               true,
		`[Bash] C:\tools\SHMEM.EXE query why`:             true,
		`[Bash] shmem add "remember this"`:                false,
		`[Bash] shmem ask`:                                false,
		`[Bash] /usr/local/bin/shmem-mcp query x`:         false,
		`[Bash] /home/user/shmem/bin/grep ask x`:          false,
		`[Bash] ~/shmem/run query x`:                      false,
		`[Bash] myshmem ask x`:                            false,
		`[Bash] grep -rn "shmem ask" docs/`:               false,
		`[Bash] echo /usr/bin/shmem query x`:              false,
		`I ran shmem ask and it answered`:                 false,
		`[Bash] /usr/local/bin/shmem queryable x`:         false,
		`[Bash] "/opt/shmem query x`:                      false,
		`[Bash] /opt/shmem/shmem.d ask x`:                 false,
	} {
		if got := isShmemQueryInvocation(in); got != want {
			t.Errorf("isShmemQueryInvocation(%q) = %v, want %v", in, got, want)
		}
	}
}
