package cli

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// --- Test fixtures ---

// cursorFixture builds a synthetic Cursor data layout under root mirroring:
//
//	<root>/User/workspaceStorage/<hash>/state.vscdb   (ItemTable)
//	<root>/User/workspaceStorage/<hash>/workspace.json
//	<root>/User/globalStorage/state.vscdb            (cursorDiskKV)
type cursorFixture struct {
	root       string
	globalDB   string
	workspaces []*cursorFixtureWorkspace
}

type cursorFixtureWorkspace struct {
	hash      string
	folder    string // e.g. "file:///Users/test/repos/myapp"
	composers []*cursorFixtureComposer
}

type cursorFixtureComposer struct {
	id          string
	name        string
	createdAt   int64 // ms epoch
	lastUpdated int64
	turns       []cursorFixtureTurn
}

type cursorFixtureTurn struct {
	bubbleID string
	turnType int // 1=user, 2=assistant
	text     string
	toolName string // optional, for assistant tool turns
	toolArgs map[string]any
	sendTime int64 // ms epoch (assistant only)
}

func newCursorFixture(t *testing.T) *cursorFixture {
	t.Helper()
	root := t.TempDir()
	return &cursorFixture{root: root}
}

func (f *cursorFixture) addWorkspace(hash, folder string) *cursorFixtureWorkspace {
	ws := &cursorFixtureWorkspace{hash: hash, folder: folder}
	f.workspaces = append(f.workspaces, ws)
	return ws
}

func (ws *cursorFixtureWorkspace) addComposer(id, name string, createdAt int64) *cursorFixtureComposer {
	c := &cursorFixtureComposer{
		id:          id,
		name:        name,
		createdAt:   createdAt,
		lastUpdated: createdAt,
	}
	ws.composers = append(ws.composers, c)
	return c
}

func (c *cursorFixtureComposer) addUser(bubbleID, text string) {
	c.turns = append(c.turns, cursorFixtureTurn{
		bubbleID: bubbleID,
		turnType: 1,
		text:     text,
	})
}

func (c *cursorFixtureComposer) addAssistant(bubbleID, text string, sendTime int64) {
	c.turns = append(c.turns, cursorFixtureTurn{
		bubbleID: bubbleID,
		turnType: 2,
		text:     text,
		sendTime: sendTime,
	})
	if sendTime > c.lastUpdated {
		c.lastUpdated = sendTime
	}
}

// addAssistantNoTiming appends an assistant turn with no timingInfo block, so
// the importer has to fall back to the conversation's createdAt. Used by
// fallback-timestamp dedup tests.
func (c *cursorFixtureComposer) addAssistantNoTiming(bubbleID, text string) {
	c.turns = append(c.turns, cursorFixtureTurn{
		bubbleID: bubbleID,
		turnType: 2,
		text:     text,
	})
}

func (c *cursorFixtureComposer) addAssistantTool(bubbleID, toolName string, args map[string]any, sendTime int64) {
	c.turns = append(c.turns, cursorFixtureTurn{
		bubbleID: bubbleID,
		turnType: 2,
		toolName: toolName,
		toolArgs: args,
		sendTime: sendTime,
	})
	if sendTime > c.lastUpdated {
		c.lastUpdated = sendTime
	}
}

// build writes the SQLite DBs and JSON sidecar files to disk.
func (f *cursorFixture) build(t *testing.T) {
	t.Helper()

	// Root is treated as the "User" directory by the importer.
	wsRoot := filepath.Join(f.root, "workspaceStorage")
	if err := os.MkdirAll(wsRoot, 0700); err != nil {
		t.Fatal(err)
	}
	globalDir := filepath.Join(f.root, "globalStorage")
	if err := os.MkdirAll(globalDir, 0700); err != nil {
		t.Fatal(err)
	}

	// Build the global DB (cursorDiskKV) once.
	f.globalDB = filepath.Join(globalDir, "state.vscdb")
	gdb := openSQLite(t, f.globalDB)
	defer gdb.Close()
	mustExec(t, gdb, "CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)")
	mustExec(t, gdb, "CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)")

	for _, ws := range f.workspaces {
		// Workspace SQLite DB + workspace.json.
		dir := filepath.Join(wsRoot, ws.hash)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if ws.folder != "" {
			data, _ := json.Marshal(map[string]string{"folder": ws.folder})
			if err := os.WriteFile(filepath.Join(dir, "workspace.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}

		wsDB := openSQLite(t, filepath.Join(dir, "state.vscdb"))
		mustExec(t, wsDB, "CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)")

		// composer.composerData lists the composer IDs.
		composerList := struct {
			AllComposers []map[string]any `json:"allComposers"`
		}{}
		for _, c := range ws.composers {
			composerList.AllComposers = append(composerList.AllComposers, map[string]any{
				"composerId": c.id,
				"name":       c.name,
				"createdAt":  c.createdAt,
			})
		}
		raw, _ := json.Marshal(composerList)
		mustExec(t, wsDB, "INSERT INTO ItemTable (key, value) VALUES (?, ?)",
			"composer.composerData", raw)
		wsDB.Close()

		// Each composer writes one composerData row + N bubbleId rows into the
		// global DB.
		for _, c := range ws.composers {
			headers := make([]map[string]any, 0, len(c.turns))
			for _, t := range c.turns {
				headers = append(headers, map[string]any{
					"bubbleId": t.bubbleID,
					"type":     t.turnType,
				})
			}
			composerData := map[string]any{
				"_v":                          3,
				"composerId":                  c.id,
				"name":                        c.name,
				"createdAt":                   c.createdAt,
				"lastUpdatedAt":               c.lastUpdated,
				"fullConversationHeadersOnly": headers,
			}
			cd, _ := json.Marshal(composerData)
			mustExec(t, gdb, "INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)",
				"composerData:"+c.id, cd)

			for _, turn := range c.turns {
				bubble := map[string]any{
					"_v":       2,
					"type":     turn.turnType,
					"bubbleId": turn.bubbleID,
					"text":     turn.text,
				}
				if turn.sendTime > 0 {
					bubble["timingInfo"] = map[string]any{
						"clientRpcSendTime": turn.sendTime,
						"clientEndTime":     turn.sendTime + 1000,
					}
				}
				if turn.toolName != "" {
					argsJSON, _ := json.Marshal(turn.toolArgs)
					bubble["toolFormerData"] = map[string]any{
						"name":   turn.toolName,
						"params": string(argsJSON),
						"status": "completed",
					}
				}
				bubbleRaw, _ := json.Marshal(bubble)
				key := fmt.Sprintf("bubbleId:%s:%s", c.id, turn.bubbleID)
				mustExec(t, gdb, "INSERT INTO cursorDiskKV (key, value) VALUES (?, ?)",
					key, bubbleRaw)
			}
		}
	}
}

func openSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// --- Tests ---

func TestDiscoverCursorWorkspaces(t *testing.T) {
	f := newCursorFixture(t)
	wsA := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")
	wsA.addComposer("composer-1", "first chat", 1745619523000)
	wsA.addComposer("composer-2", "", 1745619600000)

	wsB := f.addWorkspace("hash-bbb", "file:///Users/test/repos/beta")
	wsB.addComposer("composer-3", "beta chat", 1745619700000)

	// One workspace with no folder and no composers — should still be
	// discovered but produce no work.
	f.addWorkspace("hash-ccc", "")

	f.build(t)

	out, err := discoverCursorWorkspaces(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 3 {
		t.Fatalf("expected 3 workspaces, got %d", len(out))
	}

	byHash := map[string]cursorWorkspace{}
	for _, ws := range out {
		byHash[ws.Hash] = ws
	}
	if got := byHash["hash-aaa"].FolderPath; got != "/Users/test/repos/alpha" {
		t.Errorf("alpha folder path = %q, want /Users/test/repos/alpha", got)
	}
	if got := len(byHash["hash-aaa"].ComposerIDs); got != 2 {
		t.Errorf("alpha composers = %d, want 2", got)
	}
	if got := len(byHash["hash-bbb"].ComposerIDs); got != 1 {
		t.Errorf("beta composers = %d, want 1", got)
	}
	if got := len(byHash["hash-ccc"].ComposerIDs); got != 0 {
		t.Errorf("empty workspace composers = %d, want 0", got)
	}
}

func TestParseCursorComposer_UserAndAssistant(t *testing.T) {
	f := newCursorFixture(t)
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")
	c := ws.addComposer("composer-1", "Architecture chat", 1745619523000)
	c.addUser("u-1", "What is the architecture of this project?")
	c.addAssistant("a-1", "The project uses a multi-index retrieval architecture with SQLite storage.", 1745619530000)
	f.build(t)

	matcher := &ignore.Matcher{}
	facts, err := parseCursorComposer(f.globalDB, "composer-1", time.Time{}, matcher)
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
	if facts[0].CallerAgent != "cursor" {
		t.Errorf("expected caller_agent=cursor, got %q", facts[0].CallerAgent)
	}
	if facts[0].Metadata["imported_from"] != "cursor" {
		t.Errorf("expected imported_from=cursor metadata")
	}
	if facts[0].Metadata["composer_id"] != "composer-1" {
		t.Errorf("expected composer_id metadata, got %q", facts[0].Metadata["composer_id"])
	}

	if facts[1].Source != types.SourceLLM {
		t.Errorf("expected llm source second, got %s", facts[1].Source)
	}

	// User turn must sort before the assistant (its timestamp should be
	// 1ms before the assistant's clientRpcSendTime).
	if !facts[0].Timestamp.Before(facts[1].Timestamp) {
		t.Errorf("expected user ts (%v) before assistant ts (%v)",
			facts[0].Timestamp, facts[1].Timestamp)
	}
	expectedAsst := time.UnixMilli(1745619530000).UTC()
	if !facts[1].Timestamp.Equal(expectedAsst) {
		t.Errorf("assistant ts = %v, want %v", facts[1].Timestamp, expectedAsst)
	}
}

func TestParseCursorComposer_ToolCall(t *testing.T) {
	f := newCursorFixture(t)
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")
	c := ws.addComposer("composer-1", "tool chat", 1745619523000)
	c.addUser("u-1", "List the files in this directory please")
	c.addAssistantTool("a-1", "list_dir",
		map[string]any{"relative_workspace_path": "src/components/forms"}, 1745619530000)
	c.addAssistant("a-2", "Here are the files I found in the directory.", 1745619540000)
	f.build(t)

	facts, err := parseCursorComposer(f.globalDB, "composer-1", time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 3 {
		t.Fatalf("expected 3 facts (user + tool + text), got %d", len(facts))
	}
	// Order: user, tool, text
	if facts[1].Source != types.SourceTool {
		t.Errorf("expected tool source for second fact, got %s", facts[1].Source)
	}
	if !strings.Contains(facts[1].Content, "[list_dir]") {
		t.Errorf("expected [list_dir] prefix, got %q", facts[1].Content)
	}
	if facts[2].Source != types.SourceLLM {
		t.Errorf("expected llm source for third fact, got %s", facts[2].Source)
	}
}

func TestParseCursorComposer_SkipsShortContent(t *testing.T) {
	f := newCursorFixture(t)
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")
	c := ws.addComposer("composer-1", "short", 1745619523000)
	c.addUser("u-1", "hi")                                      // <10 chars
	c.addAssistant("a-1", "ok", 1745619530000)                  // <20 chars
	c.addUser("u-2", "this message is long enough to be saved") // long enough
	c.addAssistant("a-2", "and this assistant message also has plenty of length", 1745619540000)
	f.build(t)

	facts, err := parseCursorComposer(f.globalDB, "composer-1", time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts (short ones skipped), got %d", len(facts))
	}
}

func TestParseCursorComposer_SinceFilter(t *testing.T) {
	f := newCursorFixture(t)
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")

	// Old conversation: createdAt + lastUpdated in 2025
	old := ws.addComposer("composer-old", "old", 1735689600000) // 2025-01-01
	old.addUser("ou-1", "What was happening last year in this project?")
	old.addAssistant("oa-1", "We were doing the original prototype back then.", 1735689700000)

	// New conversation: 2026-04
	newC := ws.addComposer("composer-new", "new", 1745619523000) // 2025-04-25
	newC.addUser("nu-1", "What is the latest status update on the project?")
	newC.addAssistant("na-1", "We just finished the Cursor importer integration.", 1745619530000)
	f.build(t)

	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	oldFacts, err := parseCursorComposer(f.globalDB, "composer-old", since, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(oldFacts) != 0 {
		t.Errorf("expected 0 facts from old composer with since filter, got %d", len(oldFacts))
	}

	// Without since filter, old composer still produces facts.
	oldFacts2, err := parseCursorComposer(f.globalDB, "composer-old", time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(oldFacts2) == 0 {
		t.Errorf("expected non-zero facts from old composer without since filter")
	}
}

func TestCursorWorkspaceToProjectName(t *testing.T) {
	tests := []struct {
		name     string
		hash     string
		folder   string
		expected string
	}{
		{
			name:     "normal repo path",
			hash:     "abc123",
			folder:   "/Users/alice/repos/myapp",
			expected: "myapp",
		},
		{
			name:     "no folder falls back to hash",
			hash:     "abc123",
			folder:   "",
			expected: "abc123",
		},
		{
			name:     "uppercase repo name lowercased",
			hash:     "abc123",
			folder:   "/Users/alice/repos/MyApp",
			expected: "myapp",
		},
		{
			name:     "shmem worktree resolves to parent",
			hash:     "abc123",
			folder:   "/Users/alice/repos/shmem/.claude/worktrees/featx",
			expected: "shmem",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := cursorWorkspace{
				Hash:       tt.hash,
				FolderPath: tt.folder,
			}
			got := cursorWorkspaceToProjectName(ws)
			if got != tt.expected {
				t.Errorf("cursorWorkspaceToProjectName({hash=%q, folder=%q}) = %q, want %q",
					tt.hash, tt.folder, got, tt.expected)
			}
		})
	}
}

func TestReadCursorWorkspaceFolder(t *testing.T) {
	dir := t.TempDir()

	// Valid workspace.json
	good := filepath.Join(dir, "good.json")
	os.WriteFile(good, []byte(`{"folder": "file:///Users/test/repos/foo"}`), 0600)
	if got := readCursorWorkspaceFolder(good); got != "/Users/test/repos/foo" {
		t.Errorf("good = %q, want /Users/test/repos/foo", got)
	}

	// Missing file
	if got := readCursorWorkspaceFolder(filepath.Join(dir, "nope.json")); got != "" {
		t.Errorf("missing file should return empty, got %q", got)
	}

	// Empty folder field
	empty := filepath.Join(dir, "empty.json")
	os.WriteFile(empty, []byte(`{"folder": ""}`), 0600)
	if got := readCursorWorkspaceFolder(empty); got != "" {
		t.Errorf("empty folder should return empty, got %q", got)
	}
}

func TestFormatCursorToolUse(t *testing.T) {
	tests := []struct {
		name string
		tool *cursorToolData
		want string
	}{
		{
			name: "list_dir",
			tool: &cursorToolData{Name: "list_dir", Params: `{"relative_workspace_path":"src/"}`},
			want: "[list_dir] src/",
		},
		{
			name: "run_terminal_cmd",
			tool: &cursorToolData{Name: "run_terminal_cmd", Params: `{"command":"go test ./..."}`},
			want: "[run_terminal_cmd] go test ./...",
		},
		{
			name: "unknown tool falls back to JSON dump",
			tool: &cursorToolData{Name: "weird_tool", Params: `{"x":"y","z":1}`},
			want: "[weird_tool]",
		},
		{
			name: "nil tool",
			tool: nil,
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatCursorToolUse(tt.tool)
			// For "unknown tool" the JSON dump's exact key order is map-driven
			// so we only check the prefix.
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

func TestRunImportCursor_DryRun(t *testing.T) {
	// Stand up a fixture and point HOME at it. The importer constructs
	// the full Cursor data path under HOME.
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	// shmem also writes ~/.shmem during runs; isolate that too.
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))

	cursorUserRoot := filepath.Join(tmpHome, "Library", "Application Support", "Cursor", "User")
	if err := os.MkdirAll(cursorUserRoot, 0700); err != nil {
		t.Fatal(err)
	}

	f := &cursorFixture{root: cursorUserRoot}
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")
	c := ws.addComposer("composer-1", "Architecture", 1745619523000)
	c.addUser("u-1", "What does this codebase do?")
	c.addAssistant("a-1", "It's a memory tool for LLMs with multi-index retrieval.", 1745619530000)
	f.build(t)

	// Capture stderr to verify summary output.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	// Drain the pipe in a goroutine so writes don't block.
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

	runErr := runImportCursor(time.Time{}, true, "")
	w.Close()
	output := <-outputCh
	if runErr != nil {
		t.Fatalf("runImportCursor (dry run): %v", runErr)
	}

	if !strings.Contains(output, "Dry run") {
		t.Errorf("expected dry run summary in output, got:\n%s", output)
	}
	if !strings.Contains(output, "would import") {
		t.Errorf("expected 'would import' in output, got:\n%s", output)
	}

	// Dry run must NOT have created the project.
	if _, err := os.Stat(filepath.Join(tmpHome, ".shmem", "projects", "alpha")); err == nil {
		t.Errorf("dry run should not have created the project directory")
	}
}

func TestRunImportCursor_DedupOnRerun(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))

	cursorUserRoot := filepath.Join(tmpHome, "Library", "Application Support", "Cursor", "User")
	if err := os.MkdirAll(cursorUserRoot, 0700); err != nil {
		t.Fatal(err)
	}

	f := &cursorFixture{root: cursorUserRoot}
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/dedupe-target")
	c := ws.addComposer("composer-1", "convo", 1745619523000)
	c.addUser("u-1", "What does this codebase do exactly?")
	c.addAssistant("a-1", "It's a memory tool with multi-index retrieval and ranking.", 1745619530000)
	f.build(t)

	// First import — silence stderr.
	withSilencedStderr(t, func() {
		if err := runImportCursor(time.Time{}, false, ""); err != nil {
			t.Fatalf("first import: %v", err)
		}
	})

	// Verify some facts landed in the unified DB (tagged dedupe-target).
	count1 := unifiedDBProjectCount(t, "dedupe-target")
	if count1 == 0 {
		t.Fatalf("expected facts to be imported, got 0")
	}

	// Second import — should be a no-op due to dedup.
	withSilencedStderr(t, func() {
		if err := runImportCursor(time.Time{}, false, ""); err != nil {
			t.Fatalf("second import: %v", err)
		}
	})

	count2 := unifiedDBProjectCount(t, "dedupe-target")
	if count2 != count1 {
		t.Errorf("expected count to stay at %d after re-import, got %d", count1, count2)
	}
}

// unifiedDBProjectCount opens the unified DB and counts facts tagged with
// the given project. Helper for tests that previously used factCountFor on
// per-project DBs.
func unifiedDBProjectCount(t *testing.T, project string) int {
	t.Helper()
	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return 0
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject(project)
	if err != nil {
		t.Fatalf("AllByProject: %v", err)
	}
	return len(facts)
}

// TestParseCursorComposer_FallbackTimestampPerturbation pins the fix for
// #168: when assistant turns lack TimingInfo (older Cursor versions, or any
// turn where Cursor didn't record timing), the importer falls back to the
// conversation's createdAt. If multiple short identical turns ("Continue",
// "yes", a repeated paste) share that timestamp, dedupHash(content, ts)
// collapses them and they're silently dropped at insert. We perturb fallback
// timestamps with a per-turn microsecond offset so distinct turns hash
// distinct.
func TestParseCursorComposer_FallbackTimestampPerturbation(t *testing.T) {
	f := newCursorFixture(t)
	ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")
	c := ws.addComposer("composer-1", "fallback chat", 1745619523000)
	// Five turns with identical content and no TimingInfo. Before the fix,
	// all five would collapse to one fact under dedupHash. After: five
	// distinct facts.
	c.addUser("u-1", "What is the architecture of this project?")
	c.addAssistantNoTiming("a-1", "Continue and please proceed with the next step.")
	c.addAssistantNoTiming("a-2", "Continue and please proceed with the next step.")
	c.addAssistantNoTiming("a-3", "Continue and please proceed with the next step.")
	c.addAssistantNoTiming("a-4", "Continue and please proceed with the next step.")
	c.addAssistantNoTiming("a-5", "Continue and please proceed with the next step.")
	f.build(t)

	facts, err := parseCursorComposer(f.globalDB, "composer-1", time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	// Expect 6 facts: 1 user + 5 distinct assistant. With the bug, the
	// assistant facts would still all be emitted by parseCursorComposer
	// itself — the collapse happens at dedup. The test we care about is
	// that all 6 hash distinct under dedupHash(content, ts).
	if len(facts) != 6 {
		t.Fatalf("expected 6 facts, got %d", len(facts))
	}
	seen := make(map[uint64]int)
	for _, fact := range facts {
		seen[dedupHash(fact.Content, fact.Timestamp)]++
	}
	if len(seen) != 6 {
		t.Errorf("expected 6 distinct dedup hashes, got %d (collisions: %v)", len(seen), seen)
	}
	// Sanity check: the perturbation offsets must be small enough that they
	// don't disturb chronological ordering. All assistant fallback timestamps
	// should stay within the same millisecond bucket as createdAt.
	createdAt := time.UnixMilli(1745619523000).UTC()
	for i, fact := range facts {
		if i == 0 {
			continue // user fact
		}
		delta := fact.Timestamp.Sub(createdAt)
		if delta < 0 || delta >= time.Millisecond {
			t.Errorf("fact %d: timestamp %v deviated by %v from createdAt %v (expected [0, 1ms))",
				i, fact.Timestamp, delta, createdAt)
		}
	}
}

// TestRunImportCursor_DryRunMatchesRealRun pins the #168 contract: the
// dry-run "would import N" count and the real-run "N imported" count must
// agree on a fresh root (no facts ever lost to silent dedup).
func TestRunImportCursor_DryRunMatchesRealRun(t *testing.T) {
	// Build a fixture with several conversations, including some turns that
	// lack TimingInfo (the historical 14% silent-loss case).
	buildFixture := func(t *testing.T, cursorUserRoot string) {
		t.Helper()
		f := &cursorFixture{root: cursorUserRoot}
		ws := f.addWorkspace("hash-aaa", "file:///Users/test/repos/alpha")

		c1 := ws.addComposer("composer-1", "convo 1", 1745619523000)
		c1.addUser("c1-u-1", "What does this codebase do?")
		c1.addAssistant("c1-a-1", "It's a memory tool with multi-index retrieval.", 1745619530000)
		// Three identical short turns with no timing — the bug case.
		c1.addAssistantNoTiming("c1-a-2", "Continue and proceed with the next step.")
		c1.addAssistantNoTiming("c1-a-3", "Continue and proceed with the next step.")
		c1.addAssistantNoTiming("c1-a-4", "Continue and proceed with the next step.")

		c2 := ws.addComposer("composer-2", "convo 2", 1745619623000)
		c2.addUser("c2-u-1", "What is the dedup hash for incoming facts?")
		c2.addAssistantNoTiming("c2-a-1", "The dedup hash mixes the content with the timestamp.")
		c2.addAssistantNoTiming("c2-a-2", "The dedup hash mixes the content with the timestamp.")

		f.build(t)
	}

	// First sub-run: dry-run on a fresh root. Capture the "would import N"
	// line from stderr.
	tmpHome1 := t.TempDir()
	t.Setenv("HOME", tmpHome1)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome1, ".shmem"))
	cursorUserRoot1 := filepath.Join(tmpHome1, "Library", "Application Support", "Cursor", "User")
	if err := os.MkdirAll(cursorUserRoot1, 0700); err != nil {
		t.Fatal(err)
	}
	buildFixture(t, cursorUserRoot1)

	dryOutput := captureStderr(t, func() {
		if err := runImportCursor(time.Time{}, true, ""); err != nil {
			t.Fatalf("dry-run: %v", err)
		}
	})
	dryRunCount := parseDryRunCount(t, dryOutput)

	// Second sub-run: real-run on a separate fresh root with the same fixture
	// data. Count what's actually persisted.
	tmpHome2 := t.TempDir()
	t.Setenv("HOME", tmpHome2)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome2, ".shmem"))
	cursorUserRoot2 := filepath.Join(tmpHome2, "Library", "Application Support", "Cursor", "User")
	if err := os.MkdirAll(cursorUserRoot2, 0700); err != nil {
		t.Fatal(err)
	}
	buildFixture(t, cursorUserRoot2)

	withSilencedStderr(t, func() {
		if err := runImportCursor(time.Time{}, false, ""); err != nil {
			t.Fatalf("real-run: %v", err)
		}
	})
	realCount := unifiedDBProjectCount(t, "alpha")

	if dryRunCount != realCount {
		t.Errorf("dry-run reported %d facts but real-run persisted %d (must match: #168)\nDry-run output:\n%s",
			dryRunCount, realCount, dryOutput)
	}
	// And neither should be the dedup-collapsed value. Fixture totals:
	// 2 user + 4 assistant (convo 1: 1 timed + 3 fallback identical) +
	//          2 assistant (convo 2: 2 fallback identical) = 8 facts.
	// Pre-fix, the 3 identical fallback-timestamped turns in convo 1 would
	// collapse to 1 (losing 2) and the 2 identical turns in convo 2 would
	// collapse to 1 (losing 1), yielding only 5. The fix recovers all 8.
	const expected = 8
	if realCount != expected {
		t.Errorf("expected %d facts persisted (full uncollapsed count), got %d", expected, realCount)
	}
}

// captureStderr runs fn with os.Stderr piped into a buffer and returns the
// captured text. Used by tests that need to read what the importer printed.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	out := make(chan string, 1)
	go func() {
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				sb.Write(buf[:n])
			}
			if err != nil {
				out <- sb.String()
				return
			}
		}
	}()
	fn()
	w.Close()
	return <-out
}

// parseDryRunCount pulls the integer N out of "Dry run: would import N facts ...".
func parseDryRunCount(t *testing.T, output string) int {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, "Dry run: would import") {
			continue
		}
		var n int
		// "Dry run: would import N facts from ..."
		if _, err := fmt.Sscanf(strings.TrimSpace(line), "Dry run: would import %d", &n); err == nil {
			return n
		}
	}
	t.Fatalf("no 'Dry run: would import N' line in output:\n%s", output)
	return 0
}

func withSilencedStderr(t *testing.T, fn func()) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	defer func() {
		os.Stderr = origStderr
		w.Close()
		r.Close()
	}()
	// Drain in background so writes don't block.
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := r.Read(buf); err != nil {
				close(done)
				return
			}
		}
	}()
	fn()
	w.Close()
	<-done
}
