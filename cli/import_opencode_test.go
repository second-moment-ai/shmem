package cli

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

// openCodeFixture builds a synthetic OpenCode DB layout under a temp dir.
// Uses the current schema: message + part tables (not the legacy session_message).
type openCodeFixture struct {
	dir    string
	dbPath string
	dbConn *sql.DB
}

// openCodeFixturePart represents one part of a message in the fixture.
type openCodeFixturePart struct {
	partType string // "text", "tool", "step-start", etc.
	text     string // only used for type="text"
}

// openCodeFixtureMessage represents a message to insert into the fixture DB.
type openCodeFixtureMessage struct {
	role   string
	parts  []openCodeFixturePart
	timeMs int64
}

func newOpenCodeFixture(t *testing.T) *openCodeFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mustExecDB(t, conn,
		`CREATE TABLE session (
			id TEXT PRIMARY KEY,
			title TEXT,
			directory TEXT,
			time_created INTEGER,
			time_updated INTEGER
		)`)
	mustExecDB(t, conn,
		`CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT,
			time_created INTEGER,
			time_updated INTEGER,
			data TEXT
		)`)
	mustExecDB(t, conn,
		`CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT,
			session_id TEXT,
			time_created INTEGER,
			time_updated INTEGER,
			data TEXT
		)`)
	return &openCodeFixture{dir: dir, dbPath: dbPath, dbConn: conn}
}

func (f *openCodeFixture) addSession(t *testing.T, id, title string, timeMs int64) {
	f.addSessionWithDir(t, id, title, "", timeMs)
}

func (f *openCodeFixture) addSessionWithDir(t *testing.T, id, title, directory string, timeMs int64) {
	t.Helper()
	mustExecDB(t, f.dbConn,
		"INSERT INTO session (id, title, directory, time_created, time_updated) VALUES (?, ?, ?, ?, ?)",
		id, title, directory, timeMs, timeMs)
}

// addMessage inserts a message row and one part row per part in msg.parts.
// Part IDs are deterministic: "<msgID>-p<n>".
func (f *openCodeFixture) addMessage(t *testing.T, sessionID string, msg openCodeFixtureMessage) {
	t.Helper()
	msgID := fmt.Sprintf("msg-%s-%d", sessionID, msg.timeMs)
	msgData := fmt.Sprintf(`{"role":%q}`, msg.role)
	mustExecDB(t, f.dbConn,
		"INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)",
		msgID, sessionID, msg.timeMs, msg.timeMs, msgData)

	for i, p := range msg.parts {
		partID := fmt.Sprintf("%s-p%d", msgID, i)
		var partData string
		if p.text != "" {
			partData = fmt.Sprintf(`{"type":%q,"text":%q}`, p.partType, p.text)
		} else {
			partData = fmt.Sprintf(`{"type":%q}`, p.partType)
		}
		mustExecDB(t, f.dbConn,
			"INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?)",
			partID, msgID, sessionID, msg.timeMs+int64(i), msg.timeMs+int64(i), partData)
	}
}

func (f *openCodeFixture) close() { f.dbConn.Close() }

func mustExecDB(t *testing.T, conn *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// textMessage is a convenience constructor for a message with only text parts.
func textMessage(role string, timeMs int64, texts ...string) openCodeFixtureMessage {
	parts := make([]openCodeFixturePart, len(texts))
	for i, t := range texts {
		parts[i] = openCodeFixturePart{partType: "text", text: t}
	}
	return openCodeFixtureMessage{role: role, parts: parts, timeMs: timeMs}
}

// --- Tests ---

func TestDiscoverOpenCodeSessions(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "first session", 1745619523000)
	f.addSession(t, "sess-2", "second session", 1745619600000)
	f.addSession(t, "sess-3", "third session", 1745619700000)

	f.dbConn.Close()

	sessions, err := discoverOpenCodeSessions(f.dbPath, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 3 {
		t.Fatalf("expected 3 sessions, got %d", len(sessions))
	}
	if sessions[0].ID != "sess-1" {
		t.Errorf("expected sess-1 first, got %s", sessions[0].ID)
	}
	if sessions[1].Title != "second session" {
		t.Errorf("expected 'second session' title, got %s", sessions[1].Title)
	}
}

func TestDiscoverOpenCodeSessions_SinceFilter(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "old-sess", "old", 1735689600000) // 2025-01-01
	f.addSession(t, "new-sess", "new", 1745619523000) // 2025-04-25
	f.dbConn.Close()

	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sessions, err := discoverOpenCodeSessions(f.dbPath, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Errorf("expected 0 sessions past the since filter, got %d", len(sessions))
	}
}

func TestParseOpenCodeSession_UserAndAssistant(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "test chat", 1745619523000)
	f.addMessage(t, "sess-1", textMessage("user", 1745619530000, "What is the architecture of this project?"))
	f.addMessage(t, "sess-1", textMessage("assistant", 1745619540000, "The project uses a multi-index retrieval architecture with SQLite storage."))
	sess := openCodeSession{ID: "sess-1", Title: "test chat", TimeCreated: 1745619523000}
	f.dbConn.Close()

	facts, err := parseOpenCodeSession(f.dbPath, sess, time.Time{}, &ignore.Matcher{})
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
	if facts[0].CallerAgent != "opencode" {
		t.Errorf("expected caller_agent=opencode, got %q", facts[0].CallerAgent)
	}
	if facts[0].Metadata["imported_from"] != "opencode" {
		t.Errorf("expected imported_from=opencode, got %q", facts[0].Metadata["imported_from"])
	}
	if facts[0].Metadata["session_id"] != "sess-1" {
		t.Errorf("expected session_id=sess-1, got %q", facts[0].Metadata["session_id"])
	}

	if facts[1].Source != types.SourceLLM {
		t.Errorf("expected llm source second, got %s", facts[1].Source)
	}
	expectedTS := time.UnixMilli(1745619540000).UTC()
	if !facts[1].Timestamp.Equal(expectedTS) {
		t.Errorf("assistant ts = %v, want %v", facts[1].Timestamp, expectedTS)
	}
}

func TestParseOpenCodeSession_ToolPartsSkipped(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "", 1745619523000)
	// Assistant message: one text part + one tool part. Only text should land.
	f.addMessage(t, "sess-1", openCodeFixtureMessage{
		role: "assistant",
		parts: []openCodeFixturePart{
			{partType: "text", text: "I will read the file for you now."},
			{partType: "tool"},
		},
		timeMs: 1745619530000,
	})
	sess := openCodeSession{ID: "sess-1", TimeCreated: 1745619523000}
	f.dbConn.Close()

	facts, err := parseOpenCodeSession(f.dbPath, sess, time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (only text part), got %d", len(facts))
	}
	if facts[0].Source != types.SourceLLM {
		t.Errorf("expected llm source, got %s", facts[0].Source)
	}
	if !strings.Contains(facts[0].Content, "read the file") {
		t.Errorf("expected text content preserved, got %q", facts[0].Content)
	}
}

func TestParseOpenCodeSession_SkipsShortContent(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "", 1745619523000)
	f.addMessage(t, "sess-1", textMessage("user", 1745619530000, "hi"))      // <10 chars
	f.addMessage(t, "sess-1", textMessage("assistant", 1745619540000, "ok")) // <20 chars
	f.addMessage(t, "sess-1", textMessage("user", 1745619550000, "This message is long enough to be saved."))
	f.addMessage(t, "sess-1", textMessage("assistant", 1745619560000, "And this assistant message also has plenty of length to pass the floor."))
	sess := openCodeSession{ID: "sess-1", TimeCreated: 1745619523000}
	f.dbConn.Close()

	facts, err := parseOpenCodeSession(f.dbPath, sess, time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts (short ones skipped), got %d", len(facts))
	}
}

func TestParseOpenCodeSession_SinceFilter(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "", 1745619523000)
	f.addMessage(t, "sess-1", textMessage("user", 1735689600000, "An old message that should be filtered out."))   // 2025-01-01
	f.addMessage(t, "sess-1", textMessage("user", 1745619530000, "A newer message that passes the since filter.")) // 2025-04-25
	sess := openCodeSession{ID: "sess-1", TimeCreated: 1745619523000}
	f.dbConn.Close()

	since := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	facts, err := parseOpenCodeSession(f.dbPath, sess, since, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact (old one filtered), got %d", len(facts))
	}
	if !strings.Contains(facts[0].Content, "newer message") {
		t.Errorf("expected newer message, got %q", facts[0].Content)
	}
}

func TestParseOpenCodeSession_MultipleTextParts(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "", 1745619523000)
	// Assistant message with two text parts — should be joined into one fact.
	f.addMessage(t, "sess-1", openCodeFixtureMessage{
		role: "assistant",
		parts: []openCodeFixturePart{
			{partType: "text", text: "Here is the summary."},
			{partType: "step-finish"},
			{partType: "text", text: "And here is the detail."},
		},
		timeMs: 1745619530000,
	})
	sess := openCodeSession{ID: "sess-1", TimeCreated: 1745619523000}
	f.dbConn.Close()

	facts, err := parseOpenCodeSession(f.dbPath, sess, time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("expected 1 merged fact, got %d", len(facts))
	}
	if !strings.Contains(facts[0].Content, "summary") || !strings.Contains(facts[0].Content, "detail") {
		t.Errorf("expected both text parts joined, got %q", facts[0].Content)
	}
}

func TestRunImportOpenCode_DryRun(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))
	xdgData := filepath.Join(tmpHome, ".local", "share")
	t.Setenv("XDG_DATA_HOME", xdgData)

	openCodeDir := filepath.Join(xdgData, "opencode")
	if err := os.MkdirAll(openCodeDir, 0700); err != nil {
		t.Fatal(err)
	}

	f := newOpenCodeFixture(t)
	defer f.close()
	f.addSession(t, "sess-1", "Test Session", 1745619523000)
	f.addMessage(t, "sess-1", textMessage("user", 1745619530000, "What does this codebase do?"))
	f.addMessage(t, "sess-1", textMessage("assistant", 1745619540000, "It is a memory tool for LLMs with multi-index retrieval."))

	dbDest := filepath.Join(openCodeDir, "opencode.db")
	data, _ := os.ReadFile(f.dbPath)
	f.dbConn.Close()
	if err := os.WriteFile(dbDest, data, 0600); err != nil {
		t.Fatal(err)
	}

	output := captureStderr(t, func() {
		if err := runImportOpenCode(time.Time{}, true, ""); err != nil {
			t.Fatalf("runImportOpenCode (dry run): %v", err)
		}
	})

	if !strings.Contains(output, "Dry run") {
		t.Errorf("expected dry run summary in output, got:\n%s", output)
	}
	if !strings.Contains(output, "would import") {
		t.Errorf("expected 'would import' in output, got:\n%s", output)
	}

	if _, err := os.Stat(filepath.Join(tmpHome, ".shmem", "projects", "default")); err == nil {
		t.Errorf("dry run should not have created the project directory")
	}
}

func TestRunImportOpenCode_DedupOnRerun(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmpHome, ".shmem"))
	xdgData := filepath.Join(tmpHome, ".local", "share")
	t.Setenv("XDG_DATA_HOME", xdgData)

	openCodeDir := filepath.Join(xdgData, "opencode")
	if err := os.MkdirAll(openCodeDir, 0700); err != nil {
		t.Fatal(err)
	}

	f := newOpenCodeFixture(t)
	defer f.close()
	f.addSession(t, "sess-1", "Dedup Session", 1745619523000)
	f.addMessage(t, "sess-1", textMessage("user", 1745619530000, "What does this codebase do exactly?"))
	f.addMessage(t, "sess-1", textMessage("assistant", 1745619540000, "It is a memory tool with multi-index retrieval and ranking."))

	dbDest := filepath.Join(openCodeDir, "opencode.db")
	data, _ := os.ReadFile(f.dbPath)
	f.dbConn.Close()
	if err := os.WriteFile(dbDest, data, 0600); err != nil {
		t.Fatal(err)
	}

	withSilencedStderr(t, func() {
		if err := runImportOpenCode(time.Time{}, false, "default"); err != nil {
			t.Fatalf("first import: %v", err)
		}
	})

	count1 := openCodeUnifiedDBProjectCount(t, "default")
	if count1 == 0 {
		t.Fatalf("expected facts to be imported, got 0")
	}

	withSilencedStderr(t, func() {
		if err := runImportOpenCode(time.Time{}, false, "default"); err != nil {
			t.Fatalf("second import: %v", err)
		}
	})

	count2 := openCodeUnifiedDBProjectCount(t, "default")
	if count2 != count1 {
		t.Errorf("expected count to stay at %d after re-import, got %d", count1, count2)
	}
}

func TestOpenCodeSessionProject(t *testing.T) {
	tests := []struct {
		name      string
		directory string
		want      string
	}{
		{"empty directory falls back to default", "", "default"},
		{"directory with valid git-root basename", "/home/user/myproject", "myproject"},
		{"path with trailing slash", "/home/user/myproject/", "myproject"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sess := openCodeSession{ID: "x", Directory: tc.directory}
			got := openCodeSessionProject(sess)
			if got != tc.want {
				t.Errorf("openCodeSessionProject(%q) = %q, want %q", tc.directory, got, tc.want)
			}
		})
	}
}

func openCodeUnifiedDBProjectCount(t *testing.T, project string) int {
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

func TestOpenCodeDBPath_XDGOverride(t *testing.T) {
	customXDG := "/custom/xdg/data"
	t.Setenv("XDG_DATA_HOME", customXDG)

	path, err := openCodeDBPath()
	if err != nil {
		t.Fatal(err)
	}
	want := "/custom/xdg/data/opencode/opencode.db"
	if path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
}

func TestOpenCodeDBPath_DefaultFallback(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")

	path, err := openCodeDBPath()
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
}

func TestOpenCodeMillisToTime(t *testing.T) {
	if z := openCodeMillisToTime(0); !z.IsZero() {
		t.Errorf("expected zero time for ms=0, got %v", z)
	}
	if z := openCodeMillisToTime(-1); !z.IsZero() {
		t.Errorf("expected zero time for ms=-1, got %v", z)
	}
	ts := openCodeMillisToTime(1745619523000)
	expected := time.UnixMilli(1745619523000).UTC()
	if !ts.Equal(expected) {
		t.Errorf("got %v, want %v", ts, expected)
	}
}

func TestParseOpenCodeSession_SessionTitleInMetadata(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()

	f.addSession(t, "sess-1", "My Architecture Chat", 1745619523000)
	f.addMessage(t, "sess-1", textMessage("user", 1745619530000, "How does the indexing work in this system?"))
	sess := openCodeSession{ID: "sess-1", Title: "My Architecture Chat", TimeCreated: 1745619523000}
	f.dbConn.Close()

	facts, err := parseOpenCodeSession(f.dbPath, sess, time.Time{}, &ignore.Matcher{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) == 0 {
		t.Fatal("expected at least 1 fact")
	}
	if facts[0].Metadata["session_title"] != "My Architecture Chat" {
		t.Errorf("expected session_title='My Architecture Chat', got %q", facts[0].Metadata["session_title"])
	}
}

// --- OpenCode 2.x layout ---

// newOpenCodeV2Fixture builds a database in OpenCode 2.x's layout:
// session_v2 and session_message, with no 1.x tables.
func newOpenCodeV2Fixture(t *testing.T) *openCodeFixture {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mustExecDB(t, conn,
		`CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY,
			title TEXT,
			directory TEXT NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL
		)`)
	mustExecDB(t, conn,
		`CREATE TABLE session_message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			type TEXT NOT NULL,
			seq INTEGER NOT NULL,
			time_created INTEGER NOT NULL,
			time_updated INTEGER NOT NULL,
			data TEXT NOT NULL
		)`)
	return &openCodeFixture{dir: dir, dbPath: dbPath, dbConn: conn}
}

func (f *openCodeFixture) addV2Session(t *testing.T, id, title, directory string, timeMs int64) {
	t.Helper()
	mustExecDB(t, f.dbConn,
		"INSERT INTO session_v2 (id, title, directory, time_created, time_updated) VALUES (?, ?, ?, ?, ?)",
		id, title, directory, timeMs, timeMs)
}

// addV2Message inserts a session_message row with the given type and data
// JSON, as OpenCode 2.x writes them.
func (f *openCodeFixture) addV2Message(t *testing.T, sessionID, typ string, seq int, timeMs int64, data string) {
	t.Helper()
	mustExecDB(t, f.dbConn,
		"INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?, ?, ?)",
		fmt.Sprintf("msg-%s-%d", sessionID, seq), sessionID, typ, seq, timeMs, timeMs, data)
}

func TestParseOpenCodeSession_V2(t *testing.T) {
	f := newOpenCodeV2Fixture(t)
	defer f.close()
	f.addV2Session(t, "ses_1", "Rate limiter", "/src/api", 1794517825000)
	// Shapes copied from an OpenCode 2.2.7 database.
	f.addV2Message(t, "ses_1", "user", 4, 1794517828963,
		`{"time":{"created":1794517828963},"text":"Why does the rate limiter reject bursts?","files":[]}`)
	f.addV2Message(t, "ses_1", "assistant", 5, 1794517828973,
		`{"agent":"build","content":[{"type":"reasoning","text":"thinking it over"},{"type":"tool","tool":"read"},{"type":"text","text":"The token bucket refills once a second, so a burst drains it."}],"finish":"stop"}`)
	f.addV2Message(t, "ses_1", "idle", 10, 1794517828988, `{"outcome":"succeeded"}`)

	sessions, err := discoverOpenCodeSessions(f.dbPath, time.Time{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(sessions) != 1 || !sessions[0].V2 || sessions[0].Directory != "/src/api" {
		t.Fatalf("sessions = %+v, want one session_v2 row in /src/api", sessions)
	}
	facts, err := parseOpenCodeSession(f.dbPath, sessions[0], time.Time{}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2 (user and assistant): %+v", len(facts), facts)
	}
	if facts[0].Source != types.SourceUser || facts[0].Content != "Why does the rate limiter reject bursts?" {
		t.Errorf("fact 0 = %s %q", facts[0].Source, facts[0].Content)
	}
	if facts[1].Source != types.SourceLLM || facts[1].Content != "The token bucket refills once a second, so a burst drains it." {
		t.Errorf("fact 1 = %s %q, want only the text content", facts[1].Source, facts[1].Content)
	}
	if got := facts[1].Metadata["session_title"]; got != "Rate limiter" {
		t.Errorf("session_title = %q", got)
	}
}

func TestDiscoverOpenCodeSessions_BothLayouts(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()
	mustExecDB(t, f.dbConn, `CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT, directory TEXT, time_created INTEGER, time_updated INTEGER)`)
	mustExecDB(t, f.dbConn, `CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, time_updated INTEGER, data TEXT)`)
	f.addSession(t, "ses_old", "only in 1.x", 1000)
	f.addSession(t, "ses_both", "1.x copy", 2000)
	f.addV2Session(t, "ses_both", "2.x copy", "", 2000)
	// ses_both's 1.x turn is in message/part, plus a 2.x copy of it and a
	// later 2.x-only turn in session_message.
	f.addMessage(t, "ses_both", textMessage("user", 2100, "What did we decide about retries?"))
	f.addV2Message(t, "ses_both", "user", 1, 2100, `{"text":"What did we decide about retries?"}`)
	f.addV2Message(t, "ses_both", "user", 2, 3000, `{"text":"And about the backoff ceiling?"}`)

	sessions, err := discoverOpenCodeSessions(f.dbPath, time.Time{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	got := map[string]openCodeSession{}
	for _, s := range sessions {
		got[s.ID] = s
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(sessions), sessions)
	}
	if s := got["ses_both"]; !s.V1 || !s.V2 || s.Title != "2.x copy" {
		t.Errorf("ses_both = %+v, want one session_v2 row marked as in both layouts", s)
	}
	if s := got["ses_old"]; s.V2 {
		t.Errorf("ses_old = %+v, want it read from session", s)
	}

	facts, err := parseOpenCodeSession(f.dbPath, got["ses_both"], time.Time{}, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var contents []string
	for _, fact := range facts {
		contents = append(contents, fact.Content)
	}
	want := []string{"What did we decide about retries?", "And about the backoff ceiling?"}
	if !reflect.DeepEqual(contents, want) {
		t.Errorf("ses_both facts = %q, want both layouts' turns once each, in order: %q", contents, want)
	}

	conn, _ := sql.Open("sqlite", f.dbPath)
	defer conn.Close()
	if n, err := openCodeSessionCount(conn); err != nil || n != 2 {
		t.Errorf("openCodeSessionCount = %d, %v; want 2", n, err)
	}
}

func TestDiscoverOpenCodeSessions_UnknownLayout(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mustExecDB(t, conn, `CREATE TABLE conversations (id TEXT)`)
	conn.Close()

	if _, err := discoverOpenCodeSessions(dbPath, time.Time{}); !errors.Is(err, errUnknownOpenCodeLayout) {
		t.Errorf("err = %v, want errUnknownOpenCodeLayout", err)
	}
}

// A database with no tables yet (new, or its schema still only in the
// WAL) has no sessions; it isn't an unknown layout.
func TestDiscoverOpenCodeSessions_NoTables(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "opencode.db")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := discoverOpenCodeSessions(dbPath, time.Time{}); err != nil || len(s) != 0 {
		t.Errorf("discover = %+v, %v; want no sessions and no error", s, err)
	}
	conn, _ := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&immutable=1")
	defer conn.Close()
	if n, err := openCodeSessionCount(conn); err != nil || n != 0 {
		t.Errorf("openCodeSessionCount = %d, %v; want 0, nil", n, err)
	}
}

// An OpenCode 2.x history is offered to install with its count, and a
// layout the importer can't read is still offered, so the import reports
// why instead of install saying there's no history.
func TestProbeOpenCode_Layouts(t *testing.T) {
	home := t.TempDir()
	xdgData := filepath.Join(home, "data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	dbPath := filepath.Join(xdgData, "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}

	f := newOpenCodeV2Fixture(t)
	f.addV2Session(t, "ses_1", "", "", 1000)
	f.addV2Session(t, "ses_2", "", "", 2000)
	f.close()
	data, _ := os.ReadFile(f.dbPath)
	if err := os.WriteFile(dbPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if p := probeOpenCode(home); p == nil || p.summary != "2 sessions" {
		t.Errorf("2.x probe = %+v, want 2 sessions", p)
	}

	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mustExecDB(t, conn, `CREATE TABLE conversations (id TEXT)`)
	conn.Close()
	if p := probeOpenCode(home); p == nil || p.hint != "shmem import --from opencode" {
		t.Errorf("unknown-layout probe = %+v, want the import offered", p)
	}
}

// A subagent's session (parent_id set) opens with the parent agent's brief
// as a user turn. That brief is not the person's words: it is kept as llm
// with origin=agent. Synthetic text parts, such as an attached
// file's contents, are left out of the user's turn. Both layouts.
func TestParseOpenCodeSession_SubagentAndSynthetic(t *testing.T) {
	f := newOpenCodeFixture(t)
	defer f.close()
	mustExecDB(t, f.dbConn, `ALTER TABLE session ADD COLUMN parent_id TEXT`)
	mustExecDB(t, f.dbConn, `CREATE TABLE session_v2 (id TEXT PRIMARY KEY, parent_id TEXT, title TEXT, directory TEXT, time_created INTEGER, time_updated INTEGER)`)
	mustExecDB(t, f.dbConn, `CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, time_updated INTEGER, data TEXT)`)

	// 1.x: a top-level session whose user turn has an attached file, and a
	// subagent session under it.
	f.addSession(t, "ses_top", "top", 1000)
	f.addMessage(t, "ses_top", textMessage("user", 1100, "Review the retry policy in this file please"))
	mustExecDB(t, f.dbConn, `INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES ('syn', 'msg-ses_top-1100', 'ses_top', 1200, 1200, ?)`,
		`{"type":"text","synthetic":true,"text":"Called the Read tool with the following input: retry.go"}`)
	f.addSession(t, "ses_sub", "sub", 2000)
	mustExecDB(t, f.dbConn, `UPDATE session SET parent_id = 'ses_top' WHERE id = 'ses_sub'`)
	f.addMessage(t, "ses_sub", textMessage("user", 2100, "Find every caller of retry.Do and report back"))
	f.addMessage(t, "ses_sub", textMessage("assistant", 2200, "retry.Do has three callers: the uploader, the syncer, and the pinger."))

	// 2.x: a subagent session.
	mustExecDB(t, f.dbConn, `INSERT INTO session_v2 (id, parent_id, title, directory, time_created, time_updated) VALUES ('ses_sub2', 'ses_top', 'sub2', '', 3000, 3000)`)
	f.addV2Message(t, "ses_sub2", "user", 1, 3100, `{"text":"Check whether the backoff ceiling is configurable"}`)
	f.addV2Message(t, "ses_sub2", "assistant", 2, 3200, `{"content":[{"type":"text","text":"The ceiling is fixed at thirty seconds in backoff.go."}]}`)
	// 2.x: a top-level turn with a file inlined by `opencode run -f`.
	mustExecDB(t, f.dbConn, `INSERT INTO session_v2 (id, parent_id, title, directory, time_created, time_updated) VALUES ('ses_top2', NULL, 'top2', '', 4000, 4000)`)
	f.addV2Message(t, "ses_top2", "user", 1, 4100, `{"text":"Summarise the attached notes\n\n<file name=\"notes.txt\">\nsecret file body </file> more body\n\n</file>","files":[]}`)

	sessions, err := discoverOpenCodeSessions(f.dbPath, time.Time{})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	type saved struct {
		source  types.Source
		origin  string
		content string
	}
	var got []saved
	for _, s := range sessions {
		facts, err := parseOpenCodeSession(f.dbPath, s, time.Time{}, nil)
		if err != nil {
			t.Fatalf("parse %s: %v", s.ID, err)
		}
		for _, fact := range facts {
			got = append(got, saved{fact.Source, fact.Metadata["origin"], fact.Content})
		}
	}
	want := []saved{
		{types.SourceLLM, "agent", "Check whether the backoff ceiling is configurable"},
		{types.SourceLLM, "", "The ceiling is fixed at thirty seconds in backoff.go."},
		{types.SourceUser, "", "Summarise the attached notes"},
		{types.SourceUser, "", "Review the retry policy in this file please"},
		{types.SourceLLM, "agent", "Find every caller of retry.Do and report back"},
		{types.SourceLLM, "", "retry.Do has three callers: the uploader, the syncer, and the pinger."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("facts = %+v\nwant %+v", got, want)
	}
}
