// Package cli — OpenCode chat history importer.
//
// OpenCode stores conversations in a single SQLite database at:
//
//	$XDG_DATA_HOME/opencode/opencode.db  (falls back to ~/.local/share)
//
// OpenCode 1.x tables:
//
//	session(id, title, directory, time_created, ...)
//	  directory is the cwd when the session started — used for project routing.
//
//	message(id, session_id, time_created, data)
//	  data JSON: { "role": "user"|"assistant", "path": {"cwd": "..."}, ... }
//
//	part(id, message_id, session_id, time_created, data)
//	  data JSON: { "type": "text"|"reasoning"|"tool"|"step-start"|"step-finish", "text": "...", "synthetic": bool }
//	  Only type="text" parts are imported as fact content, and not synthetic
//	  ones: text OpenCode added to a message, such as an attached file.
//
// OpenCode 2.x tables (the 1.x ones are absent from a database 2.x created).
// A file attached with `opencode run -f` is inlined into a user turn's text
// as a <file name="…">…</file> block, which is stripped:
//
//	session_v2(id, title, directory, time_created, ...)
//
//	session_message(id, session_id, type, seq, time_created, data)
//	  type "user":      data JSON { "text": "..." }
//	  type "assistant": data JSON { "content": [{ "type": "text", "text": "..." }, ...] }
//	  Other types (e.g. "idle") carry no conversation text.
//
// A session with a parent_id is a subagent's: its user turns are the
// parent agent's brief, not the person's words, and are saved as llm with
// origin=agent, as capture saves other agents' messages.
//
// A database may hold either layout, or both; both are read, and a session
// in both is read once, from session_v2.
//
// OpenCode sessions carry a directory field; facts route to the git-root-
// derived project name for that directory, matching Cursor's behaviour.
// --project overrides all per-session routing.
package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// openCodeMessageData is the JSON stored in message.data.
type openCodeMessageData struct {
	Role string `json:"role"`
}

// openCodePartData is the JSON stored in part.data.
type openCodePartData struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"`
}

// openCodeV2MessageData is the JSON stored in session_message.data (2.x).
type openCodeV2MessageData struct {
	Text    string             `json:"text"`
	Content []openCodePartData `json:"content"`
}

// openCodeSession is a row from the session (1.x) or session_v2 (2.x)
// table, or both when a database holds the session in each layout.
type openCodeSession struct {
	ID          string
	Title       string
	Directory   string // absolute cwd when the session was started
	TimeCreated int64  // unix ms
	ParentID    string // set on a subagent's session
	V1          bool   // in session; implied when V2 is false
	V2          bool   // in session_v2
}

// openCodeTables reports which session tables conn's database has.
func openCodeTables(conn *sql.DB) (v1, v2 bool, err error) {
	rows, err := conn.Query("SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('session', 'session_v2')")
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, false, err
		}
		v1 = v1 || name == "session"
		v2 = v2 || name == "session_v2"
	}
	return v1, v2, rows.Err()
}

// openCodeSessionCount counts the sessions in conn's database across both
// layouts. It fails when the database has tables but neither session
// table, so a layout this importer doesn't know is reported rather than
// read as empty.
func openCodeSessionCount(conn *sql.DB) (int, error) {
	v1, v2, err := openCodeTables(conn)
	if err != nil {
		return 0, err
	}
	if !v1 && !v2 {
		return 0, openCodeNoSessionTables(conn)
	}
	var q string
	switch {
	case v1 && v2:
		q = "SELECT COUNT(*) FROM (SELECT id FROM session_v2 UNION SELECT id FROM session)"
	case v2:
		q = "SELECT COUNT(*) FROM session_v2"
	default:
		q = "SELECT COUNT(*) FROM session"
	}
	var n int
	err = conn.QueryRow(q).Scan(&n)
	return n, err
}

// openCodeNoSessionTables explains a database with neither session
// table: nil when it has no tables at all (a new database, or one whose
// schema is still only in its WAL, which a read-only immutable open
// doesn't see), errUnknownOpenCodeLayout otherwise.
func openCodeNoSessionTables(conn *sql.DB) error {
	var n int
	if err := conn.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	return errUnknownOpenCodeLayout
}

var errUnknownOpenCodeLayout = errors.New("no session or session_v2 table: an OpenCode database layout this version of shmem can't read")

// openCodeDBPath returns the path to opencode.db. Honors $XDG_DATA_HOME.
func openCodeDBPath() (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("get home dir: %w", err)
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "opencode", "opencode.db"), nil
}

// runImportOpenCode reads all sessions from the OpenCode SQLite database and
// ingests them into shmem. All facts route to targetProject (if set) or
// "default" — OpenCode sessions carry no cwd metadata.
func runImportOpenCode(since time.Time, dryRun bool, targetProject string) error {
	dbPath, err := openCodeDBPath()
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "Scanning %s...\n", dbPath)
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "No OpenCode data found at %s. Nothing to import.\n", dbPath)
			return nil
		}
		return fmt.Errorf("stat %s: %w", dbPath, err)
	}

	sessions, err := discoverOpenCodeSessions(dbPath, since)
	if err != nil {
		return fmt.Errorf("discover opencode sessions: %w", err)
	}
	if len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	fmt.Fprintf(os.Stderr, "Found %d sessions\n", len(sessions))

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	matchers := make(map[string]*ignore.Matcher)
	matcherFor := func(proj string) *ignore.Matcher {
		if m, ok := matchers[proj]; ok {
			return m
		}
		m, err := ignore.LoadForProjectTag(proj)
		if err != nil {
			m = ignore.Builtin() // a broken file still gets the built-in rules
		}
		matchers[proj] = m
		return m
	}

	totalImported := 0
	totalDupes := 0
	totalConvos := 0
	emptySessions := 0
	importedByProject := make(map[string]int)

	for _, sess := range sessions {
		listed := ""
		if importScope.active() {
			var ok bool
			if listed, ok = importScope.take(sess.Directory); !ok {
				continue
			}
		}
		shmemProject := importProject(targetProject, listed, func() string { return openCodeSessionProject(sess) })

		facts, err := parseOpenCodeSession(dbPath, sess, since, matcherFor(shmemProject))
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Warning: session %s: %v\n", sess.ID, err)
			continue
		}
		if len(facts) == 0 {
			emptySessions++
			continue
		}

		newCount, dupeCount, err := sink.AddBatch(shmemProject, facts, dryRun)
		if err != nil {
			return err
		}

		if dryRun {
			fmt.Fprintf(os.Stderr, "  session %s -> project=%s: %d facts\n",
				sess.ID, shmemProject, newCount)
		}
		totalImported += newCount
		totalDupes += dupeCount
		totalConvos++
		importedByProject[shmemProject] += newCount
	}

	if emptySessions > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d %s with no exportable turns.\n",
			emptySessions, plural(emptySessions, "session", "sessions"))
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s\n",
			totalImported,
			totalConvos, plural(totalConvos, "session", "sessions"))
	} else {
		fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s\n",
			totalImported, totalDupes,
			totalConvos, plural(totalConvos, "session", "sessions"))

		printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	}
	return nil
}

// discoverOpenCodeSessions opens the OpenCode SQLite DB and enumerates all
// sessions. If since is non-zero, only sessions with time_created ≥ since are
// returned (using the session-level timestamp as a cheap pre-filter before the
// per-message scan).
func discoverOpenCodeSessions(dbPath string, since time.Time) ([]openCodeSession, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&immutable=1", dbPath)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dbPath, err)
	}
	defer conn.Close()

	v1, v2, err := openCodeTables(conn)
	if err != nil {
		return nil, fmt.Errorf("read tables: %w", err)
	}
	if !v1 && !v2 {
		return nil, openCodeNoSessionTables(conn)
	}

	var out []openCodeSession
	seen := make(map[string]int) // ID → index in out
	read := func(table string, isV2 bool) error {
		parent := "''"
		if has, err := openCodeHasColumn(conn, table, "parent_id"); err != nil {
			return err
		} else if has {
			parent = "COALESCE(parent_id,'')"
		}
		rows, err := conn.Query("SELECT id, COALESCE(title,''), COALESCE(directory,''), COALESCE(time_created,0), " + parent + " FROM " + table + " ORDER BY time_created ASC")
		if err != nil {
			return fmt.Errorf("query %s: %w", table, err)
		}
		defer rows.Close()
		for rows.Next() {
			s := openCodeSession{V1: !isV2, V2: isV2}
			if err := rows.Scan(&s.ID, &s.Title, &s.Directory, &s.TimeCreated, &s.ParentID); err != nil {
				continue
			}
			if i, ok := seen[s.ID]; ok {
				out[i].V1 = true // in both layouts: keep the 2.x row, read both
				continue
			}
			if !since.IsZero() {
				ts := openCodeMillisToTime(s.TimeCreated)
				if !ts.IsZero() && ts.Before(since) {
					continue
				}
			}
			seen[s.ID] = len(out)
			out = append(out, s)
		}
		return rows.Err()
	}
	if v2 {
		if err := read("session_v2", true); err != nil {
			return nil, err
		}
	}
	if v1 {
		if err := read("session", false); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// parseOpenCodeSession reads all messages for one session and returns them as
// facts. Only message text is imported; tool calls and reasoning are skipped.
func parseOpenCodeSession(dbPath string, sess openCodeSession, since time.Time, matcher *ignore.Matcher) ([]types.Fact, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&immutable=1", dbPath)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dbPath, err)
	}
	defer conn.Close()

	callerUser := os.Getenv("SHMEM_CALLER_USER")
	baseMeta := map[string]string{
		"imported_from": "opencode",
		"session_id":    sess.ID,
	}
	if sess.Title != "" {
		baseMeta["session_title"] = sess.Title
	}

	var msgs []*openCodeMessage
	if sess.V1 || !sess.V2 {
		m, err := readOpenCodeV1Messages(conn, sess.ID)
		if err != nil {
			return nil, err
		}
		msgs = m
	}
	if sess.V2 {
		m, err := readOpenCodeV2Messages(conn, sess.ID)
		if err != nil {
			return nil, err
		}
		msgs = mergeOpenCodeMessages(msgs, m)
	}

	var facts []types.Fact
	for _, a := range msgs {
		ts := openCodeMillisToTime(a.timeCreated)
		if ts.IsZero() {
			ts = time.Now()
		}
		if !since.IsZero() && ts.Before(since) {
			continue
		}

		content := strings.TrimSpace(strings.Join(a.texts, "\n"))
		if content == "" {
			continue
		}

		var src types.Source
		var minLen int
		switch a.role {
		case "user":
			src = types.SourceUser
			minLen = 10
			if sess.ParentID != "" {
				src = types.SourceLLM // the parent agent's brief to a subagent
			}
		case "assistant":
			src = types.SourceLLM
			minLen = 20
		default:
			continue
		}
		if len(content) < minLen {
			continue
		}

		if matcher != nil {
			filtered, err := matcher.Apply(content)
			if err != nil || strings.TrimSpace(filtered) == "" {
				continue
			}
			content = filtered
		}

		meta := copyMeta(baseMeta)
		if a.role == "user" && sess.ParentID != "" {
			meta["origin"] = "agent"
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     content,
			Source:      src,
			Timestamp:   ts,
			CallerUser:  callerUser,
			CallerAgent: "opencode",
			Metadata:    meta,
		})
	}
	return facts, nil
}

// openCodeAttachedFile matches a file OpenCode 2.x inlined into a user
// turn's text (`opencode run -f`): its contents, not what the person typed.
// The capture plugin strips the same blocks (packages/shmem-opencode).
// The blocks follow the typed text, so the match runs to the end: a file
// whose body holds "</file>" is still stripped whole.
var openCodeAttachedFile = regexp.MustCompile(`(?s)\s*<file name="[^"]*">.*</file>\s*$`)

// openCodeHasColumn reports whether table has column. Older OpenCode
// databases, and test fixtures, may lack parent_id.
func openCodeHasColumn(conn *sql.DB, table, column string) (bool, error) {
	rows, err := conn.Query("SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return false, fmt.Errorf("read %s columns: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil && name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// openCodeMessage is one message's role, creation time and text, in
// either layout.
type openCodeMessage struct {
	role        string
	timeCreated int64 // unix ms
	texts       []string
}

// readOpenCodeV1Messages reads a 1.x session's messages: message rows
// joined to their type="text" part rows, in turn order.
func readOpenCodeV1Messages(conn *sql.DB, sessionID string) ([]*openCodeMessage, error) {
	const q = `
SELECT m.id, m.data, COALESCE(m.time_created,0),
       p.data
FROM message m
JOIN part p ON p.message_id = m.id
WHERE m.session_id = ?
  AND json_extract(p.data, '$.type') = 'text'
ORDER BY m.time_created ASC, p.time_created ASC`

	rows, err := conn.Query(q, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query messages for session %s: %w", sessionID, err)
	}
	defer rows.Close()

	var out []*openCodeMessage
	byID := make(map[string]*openCodeMessage)
	for rows.Next() {
		var msgID string
		var msgDataRaw, partDataRaw []byte
		var timeCreatedMs int64
		if err := rows.Scan(&msgID, &msgDataRaw, &timeCreatedMs, &partDataRaw); err != nil {
			continue
		}

		m, seen := byID[msgID]
		if !seen {
			var msg openCodeMessageData
			if err := json.Unmarshal(msgDataRaw, &msg); err != nil {
				continue
			}
			m = &openCodeMessage{role: msg.Role, timeCreated: timeCreatedMs}
			byID[msgID] = m
			out = append(out, m)
		}

		var part openCodePartData
		if err := json.Unmarshal(partDataRaw, &part); err != nil {
			continue
		}
		if t := strings.TrimSpace(part.Text); t != "" && !part.Synthetic {
			m.texts = append(m.texts, t)
		}
	}
	return out, rows.Err()
}

// readOpenCodeV2Messages reads a 2.x session's user and assistant
// messages from session_message, in turn order. An assistant message's
// text is its content items of type "text"; tool calls and reasoning are
// skipped, as in 1.x.
func readOpenCodeV2Messages(conn *sql.DB, sessionID string) ([]*openCodeMessage, error) {
	rows, err := conn.Query(`
SELECT type, data, COALESCE(time_created,0)
FROM session_message
WHERE session_id = ? AND type IN ('user', 'assistant')
ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query messages for session %s: %w", sessionID, err)
	}
	defer rows.Close()

	var out []*openCodeMessage
	for rows.Next() {
		var typ string
		var dataRaw []byte
		var timeCreatedMs int64
		if err := rows.Scan(&typ, &dataRaw, &timeCreatedMs); err != nil {
			continue
		}
		var data openCodeV2MessageData
		if err := json.Unmarshal(dataRaw, &data); err != nil {
			continue
		}
		m := &openCodeMessage{role: typ, timeCreated: timeCreatedMs}
		if t := strings.TrimSpace(openCodeAttachedFile.ReplaceAllString(data.Text, "")); t != "" {
			m.texts = append(m.texts, t)
		}
		for _, c := range data.Content {
			if t := strings.TrimSpace(c.Text); c.Type == "text" && t != "" && !c.Synthetic {
				m.texts = append(m.texts, t)
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// mergeOpenCodeMessages merges a session's 1.x and 2.x messages in time
// order, dropping a 2.x message that repeats a 1.x one, as a migrated copy
// would.
func mergeOpenCodeMessages(v1, v2 []*openCodeMessage) []*openCodeMessage {
	if len(v1) == 0 {
		return v2
	}
	key := func(m *openCodeMessage) string {
		return m.role + "\x00" + strings.Join(m.texts, "\n")
	}
	have := make(map[string]bool, len(v1))
	for _, m := range v1 {
		have[key(m)] = true
	}
	out := v1
	for _, m := range v2 {
		if !have[key(m)] {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].timeCreated < out[j].timeCreated })
	return out
}

// openCodeMillisToTime converts a millisecond epoch value to time.Time.
// Returns zero for non-positive values (OpenCode uses 0 to mean "unset").
func openCodeMillisToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// openCodeSessionProject derives a shmem project name from a session's
// directory field. Uses the git-root basename (same logic as Cursor), falling
// back to "default" if the directory is empty or the name is invalid.
func openCodeSessionProject(sess openCodeSession) string {
	if sess.Directory == "" {
		return "default"
	}
	root := resolveRepoRoot(sess.Directory)
	name := strings.ToLower(filepath.Base(root))
	if name != "" && name != "." && name != "/" && projects.ValidateProjectName(name) == nil {
		return name
	}
	return "default"
}
