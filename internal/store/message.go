package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/types"
)

// migrateFactMessage creates fact_message, an index from each captured fact
// to the harness message it came from: one row per fact whose metadata
// carries a string session_id and a message_id, tool_use_id or prompt_hash
// (see types.MetaMessageID), keyed by the fact's rowid. It is what turns a
// session's flat capture order (fact_session) into a tree: a fact's parent
// is the fact captured from its parent_message_id in the same session.
//
// It is a sibling of fact_session rather than more columns on it, so the
// two migrate independently and fact_session keeps its shape. It follows
// migrateFactSession step for step: triggers keep it in step, so raw inserts
// from older binaries are indexed too and it needs no schema-version bump;
// the table, triggers and a resume point commit in one short transaction;
// and facts already in the store are backfilled in paced batches
// (pacedBackfill), best-effort, never failing an open. It starts only once
// fact_session's backfill has finished; both draw on the open's one budget
// (openBudget). On a store too large to finish within a few opens, the
// background build finishes both, fact_session first
// (FinishSessionBackfill, metaBackfills). Until it finishes, rows for older facts may be missing: the
// tree may lack their parents, and dup_message may miss a re-delivered
// hook for them. Those facts were captured before message ids existed, so
// few carry any.
func migrateFactMessage(db *sql.DB, p *openPace) error {
	schemaMissing, pending, err := factMessageState(db)
	if err != nil {
		return err
	}
	if !schemaMissing {
		if !pending {
			return nil
		}
		return backfillFactMessageBestEffort(db, p)
	}
	if err := withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var existed int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_message'`,
		).Scan(&existed); err != nil {
			return fmt.Errorf("migrate fact_message: probe: %w", err)
		}
		// A table from before prompt_hash or parent_fact_id is rebuilt: it
		// is derived from facts.metadata, so dropping it loses nothing the
		// backfill does not restore.
		if existed > 0 {
			var hasCols int
			if err := c.QueryRowContext(ctx, factMessageColsProbe).Scan(&hasCols); err != nil {
				return fmt.Errorf("migrate fact_message: probe: %w", err)
			}
			if hasCols < 2 {
				if _, err := c.ExecContext(ctx, `DROP TABLE fact_message`); err != nil {
					return fmt.Errorf("migrate fact_message: rebuild: %w", err)
				}
				existed = 0
			}
		}
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS fact_message (
				rid                INTEGER PRIMARY KEY,
				session            TEXT NOT NULL,
				message_id         TEXT NOT NULL DEFAULT '',
				parent_message_id  TEXT NOT NULL DEFAULT '',
				tool_use_id        TEXT NOT NULL DEFAULT '',
				parent_tool_use_id TEXT NOT NULL DEFAULT '',
				prompt_hash        TEXT NOT NULL DEFAULT '',
				parent_fact_id     TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_message_msg ON fact_message(session, message_id)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_message_parent ON fact_message(session, parent_message_id, prompt_hash)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_message_tool ON fact_message(tool_use_id) WHERE tool_use_id <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_fact_message_pfact ON fact_message(parent_fact_id) WHERE parent_fact_id <> ''`,
			// Recreated, not kept, as in migrateFactSession.
			`DROP TRIGGER IF EXISTS fact_message_ai`,
			`DROP TRIGGER IF EXISTS fact_message_ad`,
			`DROP TRIGGER IF EXISTS fact_message_au`,
			// Unconditional delete first: a REPLACE conflict on facts frees
			// a rowid without firing the delete trigger.
			`CREATE TRIGGER fact_message_ai AFTER INSERT ON facts BEGIN
				DELETE FROM fact_message WHERE rid = new.rowid;
				INSERT INTO fact_message(` + messageCols + `) SELECT ` + messageRow("new") + ` WHERE ` + messageWhen("new") + `;
			END`,
			`CREATE TRIGGER fact_message_ad AFTER DELETE ON facts BEGIN
				DELETE FROM fact_message WHERE rid = old.rowid;
			END`,
			`CREATE TRIGGER fact_message_au AFTER UPDATE OF metadata ON facts BEGIN
				DELETE FROM fact_message WHERE rid = old.rowid;
				INSERT INTO fact_message(` + messageCols + `) SELECT ` + messageRow("new") + ` WHERE ` + messageWhen("new") + `;
			END`,
			`CREATE TABLE IF NOT EXISTS fact_message_backfill (done_rid INTEGER NOT NULL)`,
		}
		if existed == 0 {
			stmts = append(stmts, `DELETE FROM fact_message_backfill`,
				`INSERT INTO fact_message_backfill(done_rid) VALUES (0)`)
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate fact_message: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return backfillFactMessageBestEffort(db, p)
}

// The session id is fact_session's (sessionID: a string only); the other
// keys are coalesced to ”. %[1]s is the row's alias.
const (
	messageMeta = `(CASE WHEN json_valid(%[1]s.metadata) THEN json_extract(%[1]s.metadata, '$.%[2]s') END)`
	messageCols = `rid, session, message_id, parent_message_id, tool_use_id, parent_tool_use_id, prompt_hash, parent_fact_id`

	// factMessageColsProbe counts the columns added after fact_message
	// first shipped; fewer than 2 means the table predates them.
	factMessageColsProbe = `SELECT count(*) FROM pragma_table_info('fact_message') WHERE name IN ('prompt_hash', 'parent_fact_id')`
)

func messageStr(alias, key string) string {
	return `coalesce(` + fmt.Sprintf(messageMeta, alias, key) + `, '')`
}

// messageTextHash is the prompt_hash column: the hash of a prompt's text
// (types.MetaPromptHash) or, for a reply, of the reply's
// (types.MetaReplyHash). The fact's source tells which.
func messageTextHash(a string) string {
	return `coalesce(nullif(` + messageStr(a, types.MetaPromptHash) + `, ''), ` + messageStr(a, types.MetaReplyHash) + `)`
}

func messageWhen(a string) string {
	return fmt.Sprintf(sessionID, a) + ` <> '' AND (` + messageStr(a, types.MetaMessageID) + ` <> '' OR ` +
		messageStr(a, types.MetaToolUseID) + ` <> '' OR ` + messageTextHash(a) + ` <> '' OR ` +
		messageStr(a, types.MetaParentFactID) + ` <> '')`
}

func messageRow(a string) string {
	return a + `.rowid, ` + fmt.Sprintf(sessionID, a) + `, ` + messageStr(a, types.MetaMessageID) + `, ` +
		messageStr(a, types.MetaParentMessageID) + `, ` + messageStr(a, types.MetaToolUseID) + `, ` +
		messageStr(a, types.MetaParentToolUseID) + `, ` + messageTextHash(a) + `, ` +
		messageStr(a, types.MetaParentFactID)
}

// backfillFactMessageBestEffort runs the fact_message backfill once
// fact_session's is done, dropping any error but a read-only one, as
// backfillBestEffort does.
func backfillFactMessageBestEffort(db *sql.DB, p *openPace) error {
	var sessionPending int
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM fact_session_backfill)`).Scan(&sessionPending); err != nil || sessionPending == 1 {
		return nil
	}
	err := pacedBackfill(db, p, "fact_message", "fact_message_backfill", execFill(factMessageInsert))
	if err != nil && isReadOnlyErr(err) {
		return err
	}
	return nil
}

// factMessageInsert fills fact_message for facts with rowid in (from, to].
var factMessageInsert = `INSERT OR IGNORE INTO fact_message(` + messageCols + `) SELECT ` + messageRow("f") + ` FROM facts f
			WHERE f.rowid > ? AND f.rowid <= ? AND ` + messageWhen("f")

// factMessageState reports, reading only, whether the store lacks
// fact_message, its indexes, triggers, resume table or prompt_hash column,
// and whether a backfill is still to finish.
func factMessageState(db *sql.DB) (schemaMissing, pending bool, err error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE
		(type='table' AND name IN ('fact_message', 'fact_message_backfill')) OR
		(type='index' AND name IN ('idx_fact_message_msg', 'idx_fact_message_parent', 'idx_fact_message_tool', 'idx_fact_message_pfact')) OR
		(type='trigger' AND name IN ('fact_message_ai', 'fact_message_ad', 'fact_message_au'))`,
	).Scan(&n); err != nil {
		return false, false, fmt.Errorf("migrate fact_message: probe: %w", err)
	}
	if n < 9 {
		return true, false, nil
	}
	var hasCols int
	if err := db.QueryRow(factMessageColsProbe).Scan(&hasCols); err != nil {
		return false, false, fmt.Errorf("migrate fact_message: probe: %w", err)
	}
	if hasCols < 2 {
		return true, false, nil
	}
	var p int
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM fact_message_backfill)`).Scan(&p); err != nil {
		return false, false, fmt.Errorf("migrate fact_message: probe backfill: %w", err)
	}
	return false, p == 1, nil
}

// MessageNode is one fact's place in its session's message tree.
type MessageNode struct {
	ID              types.FactID
	Source          types.Source
	Timestamp       string // as stored
	Session         string
	MessageID       string
	ParentMessageID string
	ToolUseID       string
	ParentToolUseID string // the spawning Agent/Task call, for a subagent's root facts
	ParentFactID    string // the parent's fact, found at capture (types.MetaParentFactID)
}

const nodeSelect = `SELECT f.id, f.source, f.timestamp, m.session, m.message_id, m.parent_message_id,
	m.tool_use_id, m.parent_tool_use_id, m.parent_fact_id FROM fact_message m JOIN facts f ON f.rowid = m.rid`

func scanNodes(rows *sql.Rows) ([]MessageNode, error) {
	defer rows.Close()
	var out []MessageNode
	for rows.Next() {
		var n MessageNode
		var id, src string
		if err := rows.Scan(&id, &src, &n.Timestamp, &n.Session, &n.MessageID, &n.ParentMessageID,
			&n.ToolUseID, &n.ParentToolUseID, &n.ParentFactID); err != nil {
			return nil, err
		}
		n.ID, n.Source = types.FactID(id), types.Source(src)
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *FactStore) hasFactMessage() bool {
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_message'`).Scan(&n)
	return n > 0
}

// Node returns id's message-tree node, or nil when the fact carries no
// message or tool-use id.
func (s *FactStore) Node(id types.FactID) (*MessageNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.node(id)
}

func (s *FactStore) node(id types.FactID) (*MessageNode, error) {
	if !s.hasFactMessage() {
		return nil, nil
	}
	rows, err := s.db.Query(nodeSelect+` WHERE f.id = ?`, string(id))
	if err != nil {
		return nil, fmt.Errorf("message node: %w", err)
	}
	ns, err := scanNodes(rows)
	if err != nil || len(ns) == 0 {
		return nil, err
	}
	return &ns[0], nil
}

// FactByMessage returns the earliest-captured fact from message messageID
// in session, or "" when none was captured from it.
func (s *FactStore) FactByMessage(session, messageID string) (types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.factByMessage(session, messageID)
}

func (s *FactStore) factByMessage(session, messageID string) (types.FactID, error) {
	if session == "" || messageID == "" || !s.hasFactMessage() {
		return "", nil
	}
	var id string
	err := s.db.QueryRow(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
		WHERE m.session = ? AND m.message_id = ? ORDER BY m.rid LIMIT 1`, session, messageID).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("fact by message: %w", err)
	}
	return types.FactID(id), nil
}

// Parent returns the fact captured from id's parent message in the same
// session, or "" when there is none (a root, or a parent that was not
// captured). A subagent's root fact, whose parent in its own transcript
// is the uncaptured task prompt, falls back to the fact for the Agent/Task
// tool call that spawned it (parent_tool_use_id).
func (s *FactStore) Parent(id types.FactID) (types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n, err := s.node(id)
	if err != nil || n == nil {
		return "", err
	}
	return s.parentOf(n)
}

func (s *FactStore) parentOf(n *MessageNode) (types.FactID, error) {
	if n.ParentFactID != "" {
		var pid string
		err := s.db.QueryRow(`SELECT id FROM facts WHERE id = ?`, n.ParentFactID).Scan(&pid)
		if err == nil {
			return types.FactID(pid), nil
		}
		if err != sql.ErrNoRows {
			return "", fmt.Errorf("parent: %w", err)
		}
	}
	if n.ParentMessageID != "" {
		p, err := s.factByMessage(n.Session, n.ParentMessageID)
		if err != nil || p != "" {
			return p, err
		}
	}
	if n.ParentToolUseID != "" {
		var pid string
		err := s.db.QueryRow(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
			WHERE m.tool_use_id = ? AND m.session = ? AND m.rid <> (SELECT rowid FROM facts WHERE id = ?)
			ORDER BY m.rid LIMIT 1`, n.ParentToolUseID, n.Session, string(n.ID)).Scan(&pid)
		if err == sql.ErrNoRows {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("parent: %w", err)
		}
		return types.FactID(pid), nil
	}
	return "", nil
}

// Children returns the facts whose parent message is id's message, in
// capture order (rowid), plus, for an Agent/Task tool call, the root facts
// of the subagent it spawned.
func (s *FactStore) Children(id types.FactID) ([]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n, err := s.node(id)
	if err != nil || n == nil {
		return nil, err
	}
	var out []types.FactID
	seen := map[types.FactID]bool{n.ID: true}
	add := func(q string, args ...any) error {
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return fmt.Errorf("children: %w", err)
		}
		ids, err := scanIDs(rows)
		if err != nil {
			return err
		}
		for _, c := range ids {
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		}
		return nil
	}
	if err := add(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
		WHERE m.parent_fact_id = ? ORDER BY m.rid`, string(n.ID)); err != nil {
		return nil, err
	}
	if n.MessageID != "" {
		if err := add(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
			WHERE m.session = ? AND m.parent_message_id = ? ORDER BY m.rid`, n.Session, n.MessageID); err != nil {
			return nil, err
		}
	}
	if n.ToolUseID != "" {
		if err := add(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
			WHERE m.session = ? AND m.parent_tool_use_id = ? AND NOT EXISTS (
				SELECT 1 FROM fact_message p WHERE p.session = m.session
				AND p.message_id = m.parent_message_id AND m.parent_message_id <> '')
			ORDER BY m.rid`,
			n.Session, n.ToolUseID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Thread returns the chain of facts from the root of id's tree down to id,
// root first, walking at most maxDepth parents (maxDepth <= 0: 1000). Nil
// when id has no message node. A cycle (which well-formed transcripts never
// produce) stops the walk.
func (s *FactStore) Thread(id types.FactID, maxDepth int) ([]MessageNode, error) {
	if maxDepth <= 0 {
		maxDepth = 1000
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n, err := s.node(id)
	if err != nil || n == nil {
		return nil, err
	}
	chain := []MessageNode{*n}
	seen := map[types.FactID]bool{n.ID: true}
	for len(chain) <= maxDepth {
		p, err := s.parentOf(&chain[len(chain)-1])
		if err != nil {
			return nil, err
		}
		if p == "" || seen[p] {
			break
		}
		seen[p] = true
		pn, err := s.node(p)
		if err != nil {
			return nil, err
		}
		if pn == nil {
			break
		}
		chain = append(chain, *pn)
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain, nil
}

// MessageKey names the message a capture hook is about to save a fact
// from, for HasMessageFact.
type MessageKey struct {
	Session         string
	Source          types.Source
	MessageID       string // the transcript entry, when found
	ToolUseID       string // a tool fact's call; checked instead of MessageID
	ParentMessageID string // with PromptHash: a prompt whose own entry was not found
	PromptHash      string
}

// HasMessageFact reports whether the store under factsDir (the directory
// holding shmem.db) already has a fact for k in k.Session: for a tool
// fact, any fact of that tool call; otherwise a fact of k.Source from
// k.MessageID, or, for a prompt, one with the same parent message and
// prompt hash (types.MetaPromptHash). The last covers a prompt delivered
// again when its own transcript entry was not written at either delivery:
// its parent, resolved from the transcript's last entry, is the same each
// time. It opens shmem.db read-only for one or two indexed lookups and
// runs no migration, so a capture hook can check before it loads the
// store. A missing file or table reports false.
func HasMessageFact(factsDir string, k MessageKey) bool {
	byPrompt := k.PromptHash != "" && k.ParentMessageID != ""
	if k.Session == "" || (k.MessageID == "" && k.ToolUseID == "" && !byPrompt) {
		return false
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(factsDir, "shmem.db")+"?mode=ro&"+busyTimeoutPragma)
	if err != nil {
		return false
	}
	defer db.Close()
	exists := func(q string, args ...any) bool {
		var n int
		return db.QueryRow(q, args...).Scan(&n) == nil && n > 0
	}
	if k.ToolUseID != "" {
		return exists(`SELECT count(*) FROM fact_message WHERE tool_use_id = ? AND session = ?`,
			k.ToolUseID, k.Session)
	}
	if k.MessageID != "" && exists(`SELECT count(*) FROM fact_message m JOIN facts f ON f.rowid = m.rid
		WHERE m.session = ? AND m.message_id = ? AND f.source = ?`, k.Session, k.MessageID, string(k.Source)) {
		return true
	}
	return byPrompt && exists(`SELECT count(*) FROM fact_message m JOIN facts f ON f.rowid = m.rid
		WHERE m.session = ? AND m.parent_message_id = ? AND m.prompt_hash = ? AND f.source = ?`,
		k.Session, k.ParentMessageID, k.PromptHash, string(k.Source))
}

// TreeCoverage counts the facts in the message tree that should have a
// parent, and how many of them have a captured one (the C3 check "share
// of facts with a parent"). Each session's first fact, its opening
// prompt, can have none and is left out. Every other fact counts, even
// one that names no parent: a walk that stopped short (as at a
// compaction boundary before it was followed) is a miss, not an
// exemption.
func (s *FactStore) TreeCoverage() (inTree, withParent int, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.hasFactMessage() {
		return 0, 0, nil
	}
	err = s.db.QueryRow(`SELECT count(*), coalesce(sum(
		(m.parent_fact_id <> '' AND EXISTS (SELECT 1 FROM facts pf WHERE pf.id = m.parent_fact_id))
		OR EXISTS (SELECT 1 FROM fact_message p WHERE p.session = m.session
			AND m.parent_message_id <> '' AND p.message_id = m.parent_message_id)
		OR (m.parent_tool_use_id <> '' AND EXISTS (SELECT 1 FROM fact_message q
			WHERE q.session = m.session AND q.tool_use_id = m.parent_tool_use_id AND q.rid <> m.rid))
		), 0) FROM fact_message m
		WHERE m.rid > (SELECT min(s.rid) FROM fact_message s WHERE s.session = m.session)`).Scan(&inTree, &withParent)
	if err != nil {
		return 0, 0, fmt.Errorf("tree coverage: %w", err)
	}
	return inTree, withParent, nil
}

// FactForParent returns the id of the fact captured from a parent entry,
// or "": the fact from messageID in session; else, for a tool call, the
// fact for any of toolUseIDs; else, for a prompt, the newest prompt fact
// in session with promptHash (a prompt fact never has a message_id, since
// Claude Code writes the prompt entry after its hook returns); else, for a
// reply, the newest reply fact in session with replyHash (likewise: the
// reply's entry is written after its Stop hook). It reads read-only and
// never fails a capture: any error is "".
func FactForParent(factsDir, session, messageID string, toolUseIDs []string, promptHash, replyHash string) string {
	if session == "" || (messageID == "" && len(toolUseIDs) == 0 && promptHash == "" && replyHash == "") {
		return ""
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(factsDir, "shmem.db")+"?mode=ro&"+busyTimeoutPragma)
	if err != nil {
		return ""
	}
	defer db.Close()
	one := func(q string, args ...any) string {
		var id string
		if db.QueryRow(q, args...).Scan(&id) != nil {
			return ""
		}
		return id
	}
	if messageID != "" {
		if id := one(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
			WHERE m.session = ? AND m.message_id = ? ORDER BY m.rid LIMIT 1`, session, messageID); id != "" {
			return id
		}
	}
	for _, tu := range toolUseIDs {
		if id := one(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
			WHERE m.tool_use_id = ? AND m.session = ? ORDER BY m.rid LIMIT 1`, tu, session); id != "" {
			return id
		}
	}
	// The column holds a prompt's or a reply's hash; the metadata key says
	// which. Not the source: a prompt another agent wrote is saved as llm.
	byHash := func(hash, key string) string {
		return one(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid
			WHERE m.session = ? AND m.prompt_hash = ? AND `+messageStr("f", key)+` = ?
			ORDER BY m.rid DESC LIMIT 1`, session, hash, hash)
	}
	if promptHash != "" {
		return byHash(promptHash, types.MetaPromptHash)
	}
	if replyHash != "" {
		return byHash(replyHash, types.MetaReplyHash)
	}
	return ""
}
