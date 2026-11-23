package cli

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

// writeJSONL writes JSON objects as JSONL to a file.
func writeJSONL(t *testing.T, path string, records ...any) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, r := range records {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDiscoverClaudeSessions(t *testing.T) {
	// Create temp directory mimicking ~/.claude/projects/
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	claudeDir := filepath.Join(tmpDir, ".claude", "projects")

	// Create two project dirs with JSONL files
	proj1 := filepath.Join(claudeDir, "-Users-test-repos-alpha")
	proj2 := filepath.Join(claudeDir, "-Users-test-repos-beta")
	os.MkdirAll(proj1, 0700)
	os.MkdirAll(proj2, 0700)

	writeJSONL(t, filepath.Join(proj1, "session-1.jsonl"), map[string]string{"type": "user"})
	writeJSONL(t, filepath.Join(proj1, "session-2.jsonl"), map[string]string{"type": "user"})
	writeJSONL(t, filepath.Join(proj2, "session-3.jsonl"), map[string]string{"type": "user"})

	// Also create a non-JSONL file that should be ignored
	os.WriteFile(filepath.Join(proj1, "not-a-session"), []byte("nope"), 0600)
	// And a subdirectory that should be ignored
	os.MkdirAll(filepath.Join(proj1, "subdir"), 0700)

	// Discover all
	sessions, err := discoverClaudeSessions("", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 3 {
		t.Fatalf("expected 3 sessions, got %d", len(sessions))
	}

	// Discover filtered to one project
	sessions, err = discoverClaudeSessions("-Users-test-repos-alpha", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("expected 2 sessions for alpha, got %d", len(sessions))
	}

	// Discover with non-existent project
	_, err = discoverClaudeSessions("-Users-nonexistent", time.Time{})
	if err == nil {
		t.Fatal("expected error for non-existent project")
	}
}

func TestDiscoverClaudeSessions_SinceFilter(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	projDir := filepath.Join(tmpDir, ".claude", "projects", "-Users-test-repos-proj")
	os.MkdirAll(projDir, 0700)

	// Create a session file and backdate it
	oldPath := filepath.Join(projDir, "old-session.jsonl")
	writeJSONL(t, oldPath, map[string]string{"type": "user"})
	oldTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	os.Chtimes(oldPath, oldTime, oldTime)

	// Create a recent session
	writeJSONL(t, filepath.Join(projDir, "new-session.jsonl"), map[string]string{"type": "user"})

	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sessions, err := discoverClaudeSessions("", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session after since filter, got %d", len(sessions))
	}
	if !strings.Contains(sessions[0].Path, "new-session") {
		t.Fatalf("expected new-session, got %s", sessions[0].Path)
	}
}

func makeUserRecord(content string, ts string) map[string]any {
	return map[string]any{
		"type":      "user",
		"timestamp": ts,
		"sessionId": "test-session",
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	}
}

func makeAssistantRecord(textContent string, ts string) map[string]any {
	return map[string]any{
		"type":      "assistant",
		"timestamp": ts,
		"sessionId": "test-session",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "text", "text": textContent},
			},
		},
	}
}

func makeToolUseRecord(toolName string, input map[string]any, ts string) map[string]any {
	return map[string]any{
		"type":      "assistant",
		"timestamp": ts,
		"sessionId": "test-session",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "tool_use", "name": toolName, "input": input},
			},
		},
	}
}

func makeThinkingRecord(ts string) map[string]any {
	return map[string]any{
		"type":      "assistant",
		"timestamp": ts,
		"sessionId": "test-session",
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "thinking", "thinking": "internal reasoning here"},
			},
		},
	}
}

func TestParseClaudeSession_UserAndAssistant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		makeUserRecord("What is the architecture of this project?", "2026-03-01T10:00:00.000Z"),
		makeAssistantRecord("The project uses a multi-index retrieval architecture with SQLite storage.", "2026-03-01T10:00:05.000Z"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	if len(facts) != 2 {
		t.Fatalf("expected 2 facts, got %d", len(facts))
	}

	// Check user fact
	if facts[0].Source != types.SourceUser {
		t.Errorf("expected user source, got %s", facts[0].Source)
	}
	if !strings.Contains(facts[0].Content, "architecture") {
		t.Errorf("expected user content, got %q", facts[0].Content)
	}
	if facts[0].CallerAgent != "claude-code" {
		t.Errorf("expected caller_agent=claude-code, got %q", facts[0].CallerAgent)
	}
	if facts[0].Metadata["imported_from"] != "claude" {
		t.Errorf("expected imported_from=claude metadata")
	}

	// Check assistant fact
	if facts[1].Source != types.SourceLLM {
		t.Errorf("expected llm source, got %s", facts[1].Source)
	}
	if !strings.Contains(facts[1].Content, "multi-index") {
		t.Errorf("expected assistant content, got %q", facts[1].Content)
	}

	// Check timestamps are parsed correctly
	expected := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if !facts[0].Timestamp.Equal(expected) {
		t.Errorf("expected timestamp %v, got %v", expected, facts[0].Timestamp)
	}
}

func TestParseClaudeSession_SkipsSystemTypes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		map[string]any{
			"type":      "system",
			"timestamp": "2026-03-01T10:00:00.000Z",
			"message":   map[string]any{"content": "system stuff"},
		},
		map[string]any{
			"type":      "file-history-snapshot",
			"timestamp": "2026-03-01T10:00:01.000Z",
			"messageId": "abc",
		},
		map[string]any{
			"type":      "queue-operation",
			"timestamp": "2026-03-01T10:00:02.000Z",
			"operation": "enqueue",
		},
		makeUserRecord("This is the only real message in this session", "2026-03-01T10:00:03.000Z"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (skipping system types), got %d", len(facts))
	}
	if facts[0].Source != types.SourceUser {
		t.Errorf("expected user source, got %s", facts[0].Source)
	}
}

func TestParseClaudeSession_StripsXMLBlocks(t *testing.T) {
	prompt := fmt.Sprintf("please fix the bug\n<system-reminder>\nYou are Claude.\n</system-reminder>\n<task-notification>\n<task-id>abc</task-id>\n</task-notification>")
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		makeUserRecord(prompt, "2026-03-01T10:00:00.000Z"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	if strings.Contains(facts[0].Content, "system-reminder") {
		t.Errorf("system-reminder not stripped: %q", facts[0].Content)
	}
	if strings.Contains(facts[0].Content, "task-notification") {
		t.Errorf("task-notification not stripped: %q", facts[0].Content)
	}
	if !strings.Contains(facts[0].Content, "please fix the bug") {
		t.Errorf("actual user content lost: %q", facts[0].Content)
	}
}

func TestParseClaudeSession_ToolUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		makeToolUseRecord("Bash", map[string]any{"command": "go test -v ./internal/store/"}, "2026-03-01T10:00:00.000Z"),
		makeToolUseRecord("Read", map[string]any{"file_path": "/Users/alice/repos/shmem/internal/store/store.go"}, "2026-03-01T10:00:01.000Z"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	if len(facts) != 2 {
		t.Fatalf("expected 2 tool facts, got %d", len(facts))
	}
	for _, f := range facts {
		if f.Source != types.SourceTool {
			t.Errorf("expected tool source, got %s", f.Source)
		}
	}
	if !strings.Contains(facts[0].Content, "[Bash]") {
		t.Errorf("expected [Bash] prefix, got %q", facts[0].Content)
	}
	if !strings.Contains(facts[1].Content, "[Read]") {
		t.Errorf("expected [Read] prefix, got %q", facts[1].Content)
	}
}

func TestParseClaudeSession_SkipsThinking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		makeThinkingRecord("2026-03-01T10:00:00.000Z"),
		makeAssistantRecord("This is the visible response that is long enough", "2026-03-01T10:00:01.000Z"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	// Should only have the text response, not the thinking block
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (thinking skipped), got %d", len(facts))
	}
	if strings.Contains(facts[0].Content, "internal reasoning") {
		t.Errorf("thinking block content should not appear in facts")
	}
}

func TestParseClaudeSession_SkipsShortContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		makeUserRecord("hi", "2026-03-01T10:00:00.000Z"),      // too short (<10)
		makeAssistantRecord("ok", "2026-03-01T10:00:01.000Z"), // too short (<20)
		makeUserRecord("this message is long enough to be saved", "2026-03-01T10:00:02.000Z"),
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (short messages skipped), got %d", len(facts))
	}
}

func TestDeduplication(t *testing.T) {
	dbPath := t.TempDir()

	// Create a DB with one existing fact
	memDB, err := db.NewMemoryDB(dbPath, llm.NewMockLLM(), db.DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}

	existingTime := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	memDB.Insert("What is the architecture?", types.SourceUser, existingTime, nil)
	memDB.Save()
	memDB.Close()

	// Reopen and build dedup set
	memDB2, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB2.Close()

	dedupSet, err := buildDedupSet(memDB2)
	if err != nil {
		t.Fatal(err)
	}

	// The existing fact should be in the dedup set
	existingHash := dedupHash("What is the architecture?", existingTime)
	if !dedupSet[existingHash] {
		t.Fatal("existing fact not found in dedup set")
	}

	// A different fact should NOT be in the dedup set
	newHash := dedupHash("What is the architecture?", existingTime.Add(time.Second))
	if dedupSet[newHash] {
		t.Fatal("non-existing fact found in dedup set")
	}
}

func TestClaudeDirToProjectName(t *testing.T) {
	// Create session files with cwd fields for accurate project name extraction
	tmpDir := t.TempDir()

	makeSession := func(name string, cwd string) []sessionInfo {
		path := filepath.Join(tmpDir, name+".jsonl")
		writeJSONL(t, path, map[string]any{
			"type": "user",
			"cwd":  cwd,
			"message": map[string]any{
				"role":    "user",
				"content": "test",
			},
		})
		return []sessionInfo{{Path: path, SessionID: "test"}}
	}

	tests := []struct {
		dirName  string
		cwd      string
		expected string
	}{
		{"-Users-alice-repos-shmem", "/Users/alice/repos/shmem", "shmem"},
		{"-Users-alice-repos-libfoo", "/Users/alice/repos/libfoo", "libfoo"},
		{"-Users-alice-repos-data-scraper", "/Users/alice/repos/data-scraper", "data-scraper"},
		{"-Users-alice-repos-shmem--claude-worktrees-dashboard", "/Users/alice/repos/shmem/.claude/worktrees/dashboard", "shmem"},
	}

	for _, tt := range tests {
		t.Run(tt.dirName, func(t *testing.T) {
			sessions := makeSession(tt.dirName, tt.cwd)
			got := claudeDirToProjectName(tt.dirName, sessions)
			if got != tt.expected {
				t.Errorf("claudeDirToProjectName(%q) = %q, want %q", tt.dirName, got, tt.expected)
			}
		})
	}
}

func TestClaudeDirToProjectName_WorktreeExtractsParent(t *testing.T) {
	// For worktrees, the double-dash split should extract the parent project,
	// and the cwd should resolve to the parent repo name
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "session.jsonl")
	writeJSONL(t, path, map[string]any{
		"type":    "user",
		"cwd":     "/Users/alice/repos/shmem/.claude/worktrees/dashboard",
		"message": map[string]any{"role": "user", "content": "test"},
	})
	sessions := []sessionInfo{{Path: path, SessionID: "test"}}

	got := claudeDirToProjectName("-Users-alice-repos-shmem--claude-worktrees-dashboard", sessions)
	if got != "shmem" {
		t.Errorf("expected 'shmem' for worktree, got %q", got)
	}
}

func TestClaudeDirToProjectName_GitWorktree(t *testing.T) {
	// Simulate a git worktree: cwd has a .git file (not directory) pointing to main repo
	tmpDir := t.TempDir()

	// Create main repo structure
	mainRepo := filepath.Join(tmpDir, "repos", "myapp")
	os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "dab-3019"), 0700)

	// Create worktree directory with .git file
	worktreeDir := filepath.Join(tmpDir, "worktrees", "dab-3019")
	os.MkdirAll(worktreeDir, 0700)
	gitFile := fmt.Sprintf("gitdir: %s/.git/worktrees/dab-3019\n", mainRepo)
	os.WriteFile(filepath.Join(worktreeDir, ".git"), []byte(gitFile), 0600)

	// Create session file with cwd pointing to the worktree
	sessionPath := filepath.Join(tmpDir, "session.jsonl")
	writeJSONL(t, sessionPath, map[string]any{
		"type":    "user",
		"cwd":     worktreeDir,
		"message": map[string]any{"role": "user", "content": "test"},
	})
	sessions := []sessionInfo{{Path: sessionPath, SessionID: "test"}}

	got := claudeDirToProjectName("-Users-test-worktrees-dab-3019", sessions)
	if got != "myapp" {
		t.Errorf("expected 'myapp' for git worktree, got %q", got)
	}
}

func TestResolveRepoRoot(t *testing.T) {
	tmpDir := t.TempDir()

	t.Run("normal repo", func(t *testing.T) {
		dir := filepath.Join(tmpDir, "normal-repo")
		os.MkdirAll(filepath.Join(dir, ".git"), 0700)
		got := resolveRepoRoot(dir)
		if got != dir {
			t.Errorf("expected %q, got %q", dir, got)
		}
	})

	t.Run("shmem worktree", func(t *testing.T) {
		dir := filepath.Join(tmpDir, "repo2", ".claude", "worktrees", "feature-x")
		os.MkdirAll(dir, 0700)
		got := resolveRepoRoot(dir)
		expected := filepath.Join(tmpDir, "repo2")
		if got != expected {
			t.Errorf("expected %q, got %q", expected, got)
		}
	})

	t.Run("git worktree", func(t *testing.T) {
		mainRepo := filepath.Join(tmpDir, "main-repo")
		os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "branch-a"), 0700)

		wtDir := filepath.Join(tmpDir, "wt-branch-a")
		os.MkdirAll(wtDir, 0700)
		gitFile := fmt.Sprintf("gitdir: %s/.git/worktrees/branch-a\n", mainRepo)
		os.WriteFile(filepath.Join(wtDir, ".git"), []byte(gitFile), 0600)

		got := resolveRepoRoot(wtDir)
		if got != mainRepo {
			t.Errorf("expected %q, got %q", mainRepo, got)
		}
	})

	t.Run("git worktree relative path", func(t *testing.T) {
		mainRepo := filepath.Join(tmpDir, "rel-repo")
		os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "feat"), 0700)

		wtDir := filepath.Join(mainRepo, "worktrees", "feat")
		os.MkdirAll(wtDir, 0700)
		// Relative gitdir path
		os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: ../../.git/worktrees/feat\n"), 0600)

		got := resolveRepoRoot(wtDir)
		if got != mainRepo {
			t.Errorf("expected %q, got %q", mainRepo, got)
		}
	})

	t.Run("no git at all", func(t *testing.T) {
		dir := filepath.Join(tmpDir, "no-git")
		os.MkdirAll(dir, 0700)
		got := resolveRepoRoot(dir)
		if got != dir {
			t.Errorf("expected %q, got %q", dir, got)
		}
	})
}

func TestParseClaudeSession_ArrayContentUser(t *testing.T) {
	// Test user message with array content (tool_result shuttling)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		map[string]any{
			"type":      "user",
			"timestamp": "2026-03-01T10:00:00.000Z",
			"sessionId": "test-session",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "123", "content": "command output here"},
				},
			},
		},
		// A real user message with text in array form
		map[string]any{
			"type":      "user",
			"timestamp": "2026-03-01T10:00:01.000Z",
			"sessionId": "test-session",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": "now please fix the remaining issues in the code"},
				},
			},
		},
	)

	matcher := &ignore.Matcher{}
	facts, err := parseClaudeSession(path, "test-session", matcher)
	if err != nil {
		t.Fatal(err)
	}

	// Only the text message should produce a fact, not the tool_result
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (tool_result skipped), got %d", len(facts))
	}
	if !strings.Contains(facts[0].Content, "fix the remaining") {
		t.Errorf("expected text content, got %q", facts[0].Content)
	}
}

// Injected user-role turns are not the user's words. The transcript's own
// markers decide when present; otherwise the content's framing does.
func TestParseClaudeSession_InjectedTurns(t *testing.T) {
	rec := func(content string, fields map[string]any) map[string]any {
		r := makeUserRecord(content, "2026-03-01T10:00:00.000Z")
		for k, v := range fields {
			r[k] = v
		}
		return r
	}
	peer := map[string]any{"isMeta": true, "promptSource": "system", "origin": map[string]any{"kind": "peer"}}
	notif := map[string]any{"promptSource": "system", "origin": map[string]any{"kind": "task-notification"}}
	human := map[string]any{"promptSource": "typed", "origin": map[string]any{"kind": "human"}}

	path := filepath.Join(t.TempDir(), "session.jsonl")
	writeJSONL(t, path,
		rec("Done: tests pass on the branch.", peer),                                                // 0 agent (marker)
		rec("<task-notification>\n<task-id>a</task-id>\n</task-notification>", notif),               // 1 drop
		rec(`<scheduled-task name="daily">run the weekly report</scheduled-task>`, notif),           // 2 drop
		rec("Base directory for this skill: /x/y\n\nDo the thing.", map[string]any{"isMeta": true}), // 3 drop
		rec(`<agent-message from="w1">Old transcript: tests pass.</agent-message>`, nil),            // 4 agent (prefix)
		rec(`<ci-monitor-event pr="3">checks are green</ci-monitor-event>`, nil),                    // 5 drop (prefix)
		rec("please use option B for the cache", human),                                             // 6 user
		rec("please use option C for the cache", nil),                                               // 7 user (old)
		// 8 agent: markers without origin.kind do not hide an agent's framing
		rec(`<agent-message from="w2">Lint is clean on main.</agent-message>`, map[string]any{"isMeta": true, "promptSource": "system"}),
		// 9 user: a typed prompt after a notification, no markers
		rec("<task-notification>\n<status>done</status>\n</task-notification>\nplease rerun the nightly job", nil),
		// 10 user: a marker of an unexpected type costs only the classification
		rec("please keep the old cache path", map[string]any{"isMeta": "yes", "origin": "cli"}),
	)

	facts, err := parseClaudeSession(path, "test-session", &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	type saved struct {
		source types.Source
		origin string
	}
	got := map[string]saved{}
	for _, f := range facts {
		got[f.Content] = saved{f.Source, f.Metadata["origin"]}
	}
	want := map[string]saved{
		"Done: tests pass on the branch.":                                      {types.SourceLLM, "agent"},
		`<agent-message from="w1">Old transcript: tests pass.</agent-message>`: {types.SourceLLM, "agent"},
		"please use option B for the cache":                                    {types.SourceUser, ""},
		"please use option C for the cache":                                    {types.SourceUser, ""},
		`<agent-message from="w2">Lint is clean on main.</agent-message>`:      {types.SourceLLM, "agent"},
		"please rerun the nightly job":                                         {types.SourceUser, ""},
		"please keep the old cache path":                                       {types.SourceUser, ""},
	}
	if len(got) != len(want) {
		t.Errorf("got %d facts, want %d: %v", len(got), len(want), got)
	}
	for c, w := range want {
		if g, ok := got[c]; !ok || g != w {
			t.Errorf("%q: got %+v (present=%v), want %+v", c, g, ok, w)
		}
	}
}
