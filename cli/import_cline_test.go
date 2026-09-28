package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/types"
)

// --- Test fixtures (VS Code extension variant) ---
//
// CLI-variant fixtures live in import_cline_cli_test.go.

// clineFixture builds a synthetic Cline VS Code extension data layout
// under root:
//
//	<root>/saoudrizwan.claude-dev/tasks/<taskID>/api_conversation_history.json
//	<root>/saoudrizwan.claude-dev/tasks/<taskID>/task_metadata.json (optional)
//
// root corresponds to VS Code's globalStorage directory. Tests typically
// point SHMEM_TEST_CLINE_VSCODE_ROOT
// at <root>/saoudrizwan.claude-dev/tasks directly.
type clineFixture struct {
	root  string
	tasks []*clineFixtureTask
}

type clineFixtureTask struct {
	id       string
	cwd      string // optional task_metadata.json workspace path
	messages []any  // raw JSON-serializable messages (use map[string]any)
}

func newClineFixture(t *testing.T) *clineFixture {
	t.Helper()
	return &clineFixture{root: t.TempDir()}
}

// addTask creates a task with the given numeric ID (used as creation
// millis-epoch in the importer's startTime resolution).
func (f *clineFixture) addTask(id string) *clineFixtureTask {
	task := &clineFixtureTask{id: id}
	f.tasks = append(f.tasks, task)
	return task
}

// addUserText appends a plain-string user message.
func (t *clineFixtureTask) addUserText(text string) *clineFixtureTask {
	t.messages = append(t.messages, map[string]any{
		"role":    "user",
		"content": text,
	})
	return t
}

// addUserBlocks appends a user message whose content is an array of typed
// content blocks (matching Anthropic Messages API shape).
func (t *clineFixtureTask) addUserBlocks(blocks ...map[string]any) *clineFixtureTask {
	t.messages = append(t.messages, map[string]any{
		"role":    "user",
		"content": blocks,
	})
	return t
}

// addAssistantBlocks appends an assistant message with content blocks.
func (t *clineFixtureTask) addAssistantBlocks(blocks ...map[string]any) *clineFixtureTask {
	t.messages = append(t.messages, map[string]any{
		"role":    "assistant",
		"content": blocks,
	})
	return t
}

// withCwd sets the task_metadata.json workspace path.
func (t *clineFixtureTask) withCwd(cwd string) *clineFixtureTask {
	t.cwd = cwd
	return t
}

// build writes the fixture to disk under <root>/saoudrizwan.claude-dev/tasks/.
// Returns the path to the tasks dir (suitable for SHMEM_TEST_CLINE_VSCODE_ROOT).
func (f *clineFixture) build(t *testing.T) string {
	t.Helper()
	tasksRoot := filepath.Join(f.root, "saoudrizwan.claude-dev", "tasks")
	if err := os.MkdirAll(tasksRoot, 0700); err != nil {
		t.Fatal(err)
	}
	for _, task := range f.tasks {
		dir := filepath.Join(tasksRoot, task.id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		convo, err := json.MarshalIndent(task.messages, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "api_conversation_history.json"), convo, 0600); err != nil {
			t.Fatal(err)
		}
		if task.cwd != "" {
			md, _ := json.Marshal(map[string]any{"workspace": task.cwd})
			if err := os.WriteFile(filepath.Join(dir, "task_metadata.json"), md, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return tasksRoot
}

// --- Tests ---

func TestDiscoverClineTasks(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").addUserText("first one, plenty of words")
	f.addTask("1700000005000").addUserText("second one, also long enough")
	// Task with no api_conversation_history.json — should be skipped.
	tasksRoot := f.build(t)
	emptyDir := filepath.Join(tasksRoot, "1700000010000")
	if err := os.MkdirAll(emptyDir, 0700); err != nil {
		t.Fatal(err)
	}

	out, err := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("expected 2 tasks, got %d (%v)", len(out), out)
	}
	if out[0].ID != "1700000000000" {
		t.Errorf("expected oldest task first, got %q", out[0].ID)
	}
	if out[1].ID != "1700000005000" {
		t.Errorf("expected newer task second, got %q", out[1].ID)
	}
}

func TestDiscoverClineTasks_SinceFilter(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").addUserText("old task that should be filtered out")
	f.addTask("1800000000000").addUserText("recent task that should be kept")
	tasksRoot := f.build(t)

	// Backdate the old task's history file mtime so since-filter applies.
	old := filepath.Join(tasksRoot, "1700000000000", "api_conversation_history.json")
	oldTime := time.Date(2023, 11, 14, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	since := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	out, err := discoverClineVSCodeSessions(tasksRoot, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("expected 1 task after since filter, got %d", len(out))
	}
	if out[0].ID != "1800000000000" {
		t.Errorf("kept wrong task: %q", out[0].ID)
	}
}

func TestParseClineTask_StringContent(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").
		addUserText("What is the architecture of this project?").
		addAssistantBlocks(map[string]any{
			"type": "text",
			"text": "The project uses a multi-index retrieval architecture with SQLite storage.",
		})
	tasksRoot := f.build(t)

	tasks, err := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}

	facts, err := parseClineVSCodeSession(tasks[0], &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts, got %d", len(facts))
	}

	if facts[0].Source != types.SourceUser {
		t.Errorf("expected user source first, got %s", facts[0].Source)
	}
	if !strings.Contains(facts[0].Content, "architecture") {
		t.Errorf("user content lost: %q", facts[0].Content)
	}
	if facts[0].CallerAgent != "cline" {
		t.Errorf("expected caller_agent=cline, got %q", facts[0].CallerAgent)
	}
	if facts[0].Metadata["imported_from"] != "cline" {
		t.Errorf("expected imported_from=cline metadata")
	}
	if facts[0].Metadata["task_id"] != "1700000000000" {
		t.Errorf("expected task_id metadata, got %q", facts[0].Metadata["task_id"])
	}
	if !strings.HasSuffix(facts[0].Metadata["source_file"], "api_conversation_history.json") {
		t.Errorf("expected source_file metadata to point at api_conversation_history.json, got %q",
			facts[0].Metadata["source_file"])
	}

	if facts[1].Source != types.SourceLLM {
		t.Errorf("expected llm source second, got %s", facts[1].Source)
	}

	// Without per-turn timestamps, the importer falls back to taskStart +
	// index offset. user should sort strictly before assistant.
	if !facts[0].Timestamp.Before(facts[1].Timestamp) {
		t.Errorf("expected user ts (%v) before assistant ts (%v)",
			facts[0].Timestamp, facts[1].Timestamp)
	}
	// Task ID 1700000000000 == 2023-11-14T22:13:20Z; the user fact should
	// be at exactly that millis.
	expected := time.UnixMilli(1700000000000).UTC()
	if !facts[0].Timestamp.Equal(expected) {
		t.Errorf("user fact ts = %v, want %v", facts[0].Timestamp, expected)
	}
}

func TestParseClineTask_ToolUse(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").
		addUserText("List the files in the project src directory please").
		addAssistantBlocks(
			map[string]any{"type": "text", "text": "I'll list the files for you in a moment."},
			map[string]any{
				"type":  "tool_use",
				"name":  "list_files",
				"input": map[string]any{"path": "src/components/forms", "recursive": false},
			},
		)
	tasksRoot := f.build(t)

	tasks, err := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	facts, err := parseClineVSCodeSession(tasks[0], &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 3 {
		t.Fatalf("expected 3 facts (user + assistant text + tool), got %d: %v", len(facts), facts)
	}
	// Order: user, assistant text, assistant tool
	if facts[0].Source != types.SourceUser {
		t.Errorf("facts[0] source = %s, want user", facts[0].Source)
	}
	if facts[1].Source != types.SourceLLM {
		t.Errorf("facts[1] source = %s, want llm", facts[1].Source)
	}
	if facts[2].Source != types.SourceTool {
		t.Errorf("facts[2] source = %s, want tool", facts[2].Source)
	}
	if !strings.HasPrefix(facts[2].Content, "[list_files]") {
		t.Errorf("expected [list_files] prefix, got %q", facts[2].Content)
	}
	if !strings.Contains(facts[2].Content, "src/components/forms") {
		t.Errorf("expected tool fact to mention 'src/components/forms', got %q", facts[2].Content)
	}
}

func TestParseClineTask_StripsEnvironmentDetails(t *testing.T) {
	// Cline injects an <environment_details> block at the end of nearly
	// every user message. We must strip it so user facts contain only the
	// actual question.
	envBlock := `<environment_details>
# VSCode Visible Files
src/foo.go
# Current Working Directory (/Users/test/repos/myapp) Files
README.md
src/foo.go
</environment_details>`

	userText := "What does foo.go do?\n\n" + envBlock

	f := newClineFixture(t)
	f.addTask("1700000000000").addUserText(userText)
	tasksRoot := f.build(t)

	tasks, _ := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	facts, err := parseClineVSCodeSession(tasks[0], &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact, got %d", len(facts))
	}
	if strings.Contains(facts[0].Content, "environment_details") {
		t.Errorf("expected environment_details block stripped, got: %q", facts[0].Content)
	}
	if strings.Contains(facts[0].Content, "VSCode Visible Files") {
		t.Errorf("expected env details lines stripped, got: %q", facts[0].Content)
	}
	if !strings.Contains(facts[0].Content, "foo.go") {
		t.Errorf("expected user question preserved, got: %q", facts[0].Content)
	}
}

func TestParseClineTask_SkipsShortContent(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").
		addUserText("hi").                                                // <10 chars → drop
		addAssistantBlocks(map[string]any{"type": "text", "text": "ok"}). // <20 chars → drop
		addUserText("this user message is long enough to be saved").
		addAssistantBlocks(map[string]any{"type": "text", "text": "and this assistant message also has plenty of length"})
	tasksRoot := f.build(t)

	tasks, _ := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	facts, err := parseClineVSCodeSession(tasks[0], &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts (short ones dropped), got %d: %v", len(facts), facts)
	}
}

func TestParseClineTask_SkipsToolResults(t *testing.T) {
	// Cline's API protocol re-sends tool results inside the *next* user
	// turn (Anthropic Messages API shape). The importer should treat
	// these as noise — the tool_use itself was already captured on the
	// previous assistant turn.
	f := newClineFixture(t)
	f.addTask("1700000000000").
		addUserText("Please list the files in the source directory now").
		addAssistantBlocks(map[string]any{
			"type":  "tool_use",
			"name":  "list_files",
			"input": map[string]any{"path": "src/components/forms"},
		}).
		addUserBlocks(
			map[string]any{
				"type":    "tool_result",
				"content": "foo.go\nbar.go\nbaz.go",
			},
			map[string]any{
				"type": "text",
				"text": "Now what is bar.go doing inside this project?",
			},
		)
	tasksRoot := f.build(t)

	tasks, _ := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	facts, err := parseClineVSCodeSession(tasks[0], &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	// Expect: user-1 + tool_use + user-2-text (tool_result is silently dropped).
	if len(facts) != 3 {
		t.Fatalf("expected 3 facts, got %d: %v", len(facts), facts)
	}
	for _, f := range facts {
		if strings.Contains(f.Content, "foo.go\nbar.go\nbaz.go") {
			t.Errorf("tool_result content should be skipped, found in fact: %q", f.Content)
		}
	}
}

func TestClineTaskToProjectName_FromMetadata(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").
		withCwd("/Users/test/repos/myapp").
		addUserText("What does this codebase do exactly?")
	tasksRoot := f.build(t)

	tasks, _ := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	got := clineSessionProjectName(tasks[0])
	if got != "myapp" {
		t.Errorf("clineSessionProjectName = %q, want myapp", got)
	}
}

func TestClineTaskToProjectName_FromEnvironmentDetails(t *testing.T) {
	envBlock := `<environment_details>
# VSCode Visible Files
src/foo.go
# Current Working Directory (/Users/test/repos/anotherapp) Files
README.md
</environment_details>`
	userText := "Help me understand this codebase\n\n" + envBlock

	f := newClineFixture(t)
	f.addTask("1700000000000").addUserText(userText)
	tasksRoot := f.build(t)

	tasks, _ := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	got := clineSessionProjectName(tasks[0])
	if got != "anotherapp" {
		t.Errorf("clineSessionProjectName (from env_details) = %q, want anotherapp", got)
	}
}

func TestClineTaskToProjectName_DefaultsWhenUnknown(t *testing.T) {
	f := newClineFixture(t)
	f.addTask("1700000000000").addUserText("a question with no workspace hints visible")
	tasksRoot := f.build(t)

	tasks, _ := discoverClineVSCodeSessions(tasksRoot, time.Time{})
	got := clineSessionProjectName(tasks[0])
	if got != "default" {
		t.Errorf("expected default fallback, got %q", got)
	}
}

func TestFormatClineToolUse(t *testing.T) {
	tests := []struct {
		name  string
		tool  string
		input string
		want  string
	}{
		{
			name:  "read_file",
			tool:  "read_file",
			input: `{"path":"src/foo.go"}`,
			want:  "[read_file] src/foo.go",
		},
		{
			name:  "execute_command",
			tool:  "execute_command",
			input: `{"command":"go test ./..."}`,
			want:  "[execute_command] go test ./...",
		},
		{
			name:  "list_files default path",
			tool:  "list_files",
			input: `{}`,
			want:  "[list_files] .",
		},
		{
			name:  "use_mcp_tool",
			tool:  "use_mcp_tool",
			input: `{"server_name":"github","tool_name":"create_pr","arguments":{}}`,
			want:  "[use_mcp_tool] github/create_pr",
		},
		{
			name:  "empty input",
			tool:  "read_file",
			input: ``,
			want:  "[read_file]",
		},
		{
			name:  "unknown tool falls back to JSON dump",
			tool:  "weird_tool",
			input: `{"x":"y"}`,
			want:  `[weird_tool] {"x":"y"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatClineToolUse(tt.tool, json.RawMessage(tt.input))
			// JSON dump's key order is map-driven for >1 keys; in our cases
			// we only test single-key fallbacks, but be permissive on the
			// "unknown tool" prefix.
			if tt.name == "unknown tool falls back to JSON dump" {
				if !strings.HasPrefix(got, "[weird_tool]") {
					t.Errorf("got %q, want prefix [weird_tool]", got)
				}
				return
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClineMessageTimestamp(t *testing.T) {
	tests := []struct {
		name string
		msg  clineMessage
		want time.Time
	}{
		{
			name: "snake_case timestamp",
			msg:  clineMessage{Timestamp: 1700000000000},
			want: time.UnixMilli(1700000000000).UTC(),
		},
		{
			name: "camelCase ts",
			msg:  clineMessage{Ts: 1700000000000},
			want: time.UnixMilli(1700000000000).UTC(),
		},
		{
			name: "ISO 8601 string",
			msg:  clineMessage{TimestampStr: "2024-01-15T12:00:00Z"},
			want: time.Date(2024, 1, 15, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "none → zero",
			msg:  clineMessage{},
			want: time.Time{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := clineMessageTimestamp(tt.msg)
			if !got.Equal(tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunImportCline_DryRun(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))
	// Pin the CLI root to a non-existent path so this VS-Code-only test
	// doesn't accidentally pick up the dev's real ~/.cline data.
	t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", filepath.Join(tmpHome, "no-cline-cli"))

	f := newClineFixture(t)
	f.addTask("1700000000000").
		withCwd("/Users/test/repos/alpha").
		addUserText("What does this codebase do?").
		addAssistantBlocks(map[string]any{
			"type": "text",
			"text": "It's a memory tool for LLMs with multi-index retrieval.",
		})
	tasksRoot := f.build(t)
	t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", tasksRoot)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	outputCh := make(chan string, 1)
	go func() {
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				sb.Write(buf[:n])
			}
			if err != nil {
				outputCh <- sb.String()
				return
			}
		}
	}()

	runErr := runImportCline(time.Time{}, true, "")
	w.Close()
	output := <-outputCh
	if runErr != nil {
		t.Fatalf("runImportCline (dry run): %v", runErr)
	}

	if !strings.Contains(output, "Dry run") {
		t.Errorf("expected 'Dry run' in output, got:\n%s", output)
	}
	if !strings.Contains(output, "would import") {
		t.Errorf("expected 'would import' in output, got:\n%s", output)
	}

	// Dry run must NOT have created any project state on disk.
	if _, err := os.Stat(filepath.Join(tmpHome, ".shmem", "projects", "alpha")); err == nil {
		t.Errorf("dry run should not have created the project directory")
	}
}

func TestRunImportCline_NoData(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))
	// Point both variant roots at non-existent dirs.
	t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", filepath.Join(tmpHome, "no-vscode-tasks"))
	t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", filepath.Join(tmpHome, "no-cli-sessions"))

	withSilencedStderr(t, func() {
		if err := runImportCline(time.Time{}, false, ""); err != nil {
			t.Errorf("expected nil error when no Cline data present, got %v", err)
		}
	})
}

func TestRunImportCline_DedupOnRerun(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))
	t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", filepath.Join(tmpHome, "no-cline-cli"))

	f := newClineFixture(t)
	f.addTask("1700000000000").
		withCwd("/Users/test/repos/dedupe-target-cline").
		addUserText("What does this codebase do exactly?").
		addAssistantBlocks(map[string]any{
			"type": "text",
			"text": "It's a memory tool with multi-index retrieval and ranking.",
		})
	tasksRoot := f.build(t)
	t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", tasksRoot)

	withSilencedStderr(t, func() {
		if err := runImportCline(time.Time{}, false, ""); err != nil {
			t.Fatalf("first import: %v", err)
		}
	})

	count1 := unifiedDBProjectCount(t, "dedupe-target-cline")
	if count1 == 0 {
		t.Fatalf("expected facts to land in dedupe-target-cline, got 0")
	}

	withSilencedStderr(t, func() {
		if err := runImportCline(time.Time{}, false, ""); err != nil {
			t.Fatalf("second import: %v", err)
		}
	})

	count2 := unifiedDBProjectCount(t, "dedupe-target-cline")
	if count2 != count1 {
		t.Errorf("expected count to stay at %d after re-import, got %d", count1, count2)
	}
}
