package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// addMsgFact adds a fact in session S with the given message-tree keys.
func addMsgFact(t *testing.T, s *FactStore, id string, src types.Source, minute int, kv ...string) {
	t.Helper()
	meta := map[string]string{"session_id": "S"}
	for i := 0; i+1 < len(kv); i += 2 {
		meta[kv[i]] = kv[i+1]
	}
	f := types.Fact{ID: types.FactID(id), Content: id, Source: src,
		Timestamp: sessionBase.Add(time.Duration(minute) * time.Minute), Metadata: meta}
	if err := s.Add(f); err != nil {
		t.Fatal(err)
	}
}

func ids(ns []MessageNode) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = string(n.ID)
	}
	return out
}

// A turn: prompt -> tool call -> reply, then the next prompt; and a
// subagent spawned by an Agent tool call, whose first fact's parent (the
// task prompt) was never captured.
func buildTree(t *testing.T, s *FactStore) {
	addMsgFact(t, s, "p1", types.SourceUser, 0, types.MetaMessageID, "u1", types.MetaParentMessageID, "")
	addMsgFact(t, s, "t1", types.SourceTool, 1, types.MetaMessageID, "a1", types.MetaParentMessageID, "u1", types.MetaToolUseID, "toolu_1")
	addMsgFact(t, s, "sub1", types.SourceTool, 2, types.MetaMessageID, "sa1", types.MetaParentMessageID, "su0",
		types.MetaToolUseID, "toolu_s1", types.MetaParentToolUseID, "toolu_agent", types.MetaSubagentID, "ag1")
	addMsgFact(t, s, "sub2", types.SourceTool, 3, types.MetaMessageID, "sa2", types.MetaParentMessageID, "sa1",
		types.MetaToolUseID, "toolu_s2", types.MetaParentToolUseID, "toolu_agent", types.MetaSubagentID, "ag1")
	addMsgFact(t, s, "agent", types.SourceTool, 4, types.MetaMessageID, "a2", types.MetaParentMessageID, "a1", types.MetaToolUseID, "toolu_agent")
	addMsgFact(t, s, "r1", types.SourceLLM, 5, types.MetaMessageID, "a3", types.MetaParentMessageID, "a2")
	addMsgFact(t, s, "p2", types.SourceUser, 6, types.MetaMessageID, "u2", types.MetaParentMessageID, "a3")
	// No message keys: not in the tree.
	addSessionFact(t, s, "loose", "S", 7)
}

func TestMessageTree_ParentChildrenThread(t *testing.T) {
	s := newTestStore(t)
	buildTree(t, s)

	for _, c := range []struct{ id, parent string }{
		{"p1", ""}, {"t1", "p1"}, {"agent", "t1"}, {"r1", "agent"}, {"p2", "r1"},
		{"sub1", "agent"}, // root of the subagent: falls back to the spawning call
		{"sub2", "sub1"},
		{"loose", ""},
	} {
		got, err := s.Parent(types.FactID(c.id))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.parent {
			t.Errorf("Parent(%s) = %q, want %q", c.id, got, c.parent)
		}
	}

	kids, err := s.Children("agent")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := idStrings(kids), []string{"r1", "sub1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Children(agent) = %v, want %v", got, want)
	}
	kids, _ = s.Children("t1")
	if got, want := idStrings(kids), []string{"agent"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Children(t1) = %v, want %v", got, want)
	}

	th, err := s.Thread("p2", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(th), []string{"p1", "t1", "agent", "r1", "p2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Thread(p2) = %v, want %v", got, want)
	}
	th, _ = s.Thread("sub2", 0)
	if got, want := ids(th), []string{"p1", "t1", "agent", "sub1", "sub2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Thread(sub2) = %v, want %v", got, want)
	}
	th, _ = s.Thread("p2", 2)
	if got, want := ids(th), []string{"agent", "r1", "p2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Thread(p2, 2) = %v, want %v", got, want)
	}
	if th, _ := s.Thread("loose", 0); th != nil {
		t.Errorf("Thread(loose) = %v, want nil", ids(th))
	}

	// The session's first fact (the root prompt) is left out; every other
	// tree fact has a captured parent.
	if n, p, err := s.TreeCoverage(); err != nil || n != 6 || p != 6 {
		t.Errorf("TreeCoverage = %d, %d, %v; want 6, 6", n, p, err)
	}

	if id, _ := s.FactByMessage("S", "a3"); id != "r1" {
		t.Errorf("FactByMessage(S, a3) = %q, want r1", id)
	}
	if id, _ := s.FactByMessage("other", "a3"); id != "" {
		t.Errorf("FactByMessage in another session = %q, want empty", id)
	}
}

func idStrings(in []types.FactID) []string {
	out := make([]string, len(in))
	for i, id := range in {
		out[i] = string(id)
	}
	return out
}

// Raw INSERTs, as an older binary that knows nothing of fact_message would
// write, are indexed by the trigger; facts written before the table
// existed are filled by the backfill on the next open.
func TestFactMessage_TriggerAndBackfill(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	raw, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ins := func(id, meta string) {
		t.Helper()
		if _, err := raw.Exec(`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES(?, ?, 'tool', ?, ?)`,
			id, id, sessionBase.Format(time.RFC3339Nano), meta); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		var n int
		if err := raw.QueryRow(`SELECT count(*) FROM fact_message`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	ins("trig", `{"session_id":"S","message_id":"m1","parent_message_id":"m0","tool_use_id":"toolu_x"}`)
	ins("nomsg", `{"session_id":"S"}`)
	ins("nosession", `{"message_id":"m9"}`)
	ins("badjson", `{not json`)
	if got := count(); got != 1 {
		t.Fatalf("after trigger: %d rows, want 1", got)
	}
	var mid, pid, tid string
	if err := raw.QueryRow(`SELECT message_id, parent_message_id, tool_use_id FROM fact_message`).Scan(&mid, &pid, &tid); err != nil {
		t.Fatal(err)
	}
	if mid != "m1" || pid != "m0" || tid != "toolu_x" {
		t.Errorf("row = %q %q %q", mid, pid, tid)
	}

	// Drop the table and triggers, write as a pre-C3 binary would, and
	// reopen: the backfill indexes both facts.
	for _, q := range []string{`DROP TRIGGER fact_message_ai`, `DROP TRIGGER fact_message_ad`,
		`DROP TRIGGER fact_message_au`, `DROP TABLE fact_message`} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	ins("old", `{"session_id":"S","message_id":"m2","parent_message_id":"m1"}`)
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := count(); got != 2 {
		t.Fatalf("after backfill: %d rows, want 2", got)
	}
	if p, _ := s.Parent("old"); p != "trig" {
		t.Errorf("Parent(old) = %q, want trig", p)
	}

	// The dup check reads the same index without opening the store.
	if !HasMessageFact(dir, MessageKey{Session: "S", MessageID: "m2", Source: types.SourceTool}) {
		t.Error("HasMessageFact(S, m2, tool) = false")
	}
	if HasMessageFact(dir, MessageKey{Session: "S", MessageID: "m2", Source: types.SourceUser}) {
		t.Error("HasMessageFact(S, m2, user) = true: kind must match")
	}
	if !HasMessageFact(dir, MessageKey{Session: "S", ToolUseID: "toolu_x", Source: types.SourceTool}) {
		t.Error("HasMessageFact by tool_use_id = false")
	}
	if HasMessageFact(filepath.Join(t.TempDir(), "none"), MessageKey{Session: "S", MessageID: "m2", Source: types.SourceTool}) {
		t.Error("HasMessageFact on a missing store = true")
	}
}

// A prompt fact with no message id (its entry was not yet written) is
// indexed by its parent and prompt hash, and found again by them; a
// fact_message from before prompt_hash is rebuilt on open.
func TestFactMessage_PromptHash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	raw, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Rewind fact_message to its shape before prompt_hash, with a prompt
	// fact written meanwhile that it could not index.
	for _, q := range []string{`DROP TRIGGER fact_message_ai`, `DROP TRIGGER fact_message_ad`,
		`DROP TRIGGER fact_message_au`, `DROP TABLE fact_message`,
		`CREATE TABLE fact_message (rid INTEGER PRIMARY KEY, session TEXT NOT NULL,
			message_id TEXT NOT NULL DEFAULT '', parent_message_id TEXT NOT NULL DEFAULT '',
			tool_use_id TEXT NOT NULL DEFAULT '', parent_tool_use_id TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX idx_fact_message_msg ON fact_message(session, message_id)`,
		`CREATE INDEX idx_fact_message_parent ON fact_message(session, parent_message_id)`,
		`CREATE INDEX idx_fact_message_tool ON fact_message(tool_use_id) WHERE tool_use_id <> ''`,
		`CREATE TRIGGER fact_message_ai AFTER INSERT ON facts WHEN 0 BEGIN SELECT 1; END`,
		`CREATE TRIGGER fact_message_ad AFTER DELETE ON facts BEGIN SELECT 1; END`,
		`CREATE TRIGGER fact_message_au AFTER UPDATE ON facts BEGIN SELECT 1; END`} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if _, err := raw.Exec(`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES('p', 'p', 'user', ?, ?)`,
		sessionBase.Format(time.RFC3339Nano), `{"session_id":"S","parent_message_id":"a4","prompt_hash":"h1"}`); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := MessageKey{Session: "S", Source: types.SourceUser, ParentMessageID: "a4", PromptHash: "h1"}
	if !HasMessageFact(dir, key) {
		t.Error("prompt not found by parent and hash after rebuild")
	}
	for _, k := range []MessageKey{
		{Session: "S", Source: types.SourceUser, ParentMessageID: "a4", PromptHash: "h2"}, // other text
		{Session: "S", Source: types.SourceUser, ParentMessageID: "a5", PromptHash: "h1"}, // other turn
		{Session: "S", Source: types.SourceUser, PromptHash: "h1"},                        // no parent: no check
		{Session: "T", Source: types.SourceUser, ParentMessageID: "a4", PromptHash: "h1"}, // other session
	} {
		if HasMessageFact(dir, k) {
			t.Errorf("HasMessageFact(%+v) = true", k)
		}
	}
}

func messageRows(t *testing.T, s *FactStore) []string {
	t.Helper()
	r, err := s.db.Query(`SELECT f.id FROM fact_message m JOIN facts f ON f.rowid = m.rid ORDER BY m.rid`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := scanIDs(r)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(got))
	for i, id := range got {
		out[i] = string(id)
	}
	return out
}

// fact_message is backfilled in paced batches like fact_session, and only
// once fact_session's backfill is done; later opens finish it.
func TestFactMessage_BackfillAfterSessionAcrossOpens(t *testing.T) {
	pace(t, 1, 0, 0) // one batch of one rowid per open
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"m1", "m2"} {
		addMsgFact(t, s, id, types.SourceTool, i, types.MetaMessageID, id)
	}
	dropFactSession(t, s)
	for _, q := range []string{`DROP TRIGGER fact_message_ai`, `DROP TRIGGER fact_message_ad`,
		`DROP TRIGGER fact_message_au`, `DROP TABLE fact_message`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	open := func() *FactStore {
		t.Helper()
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Open 1 backfills fact_session's first rowid only, and open 2
	// finishes it, which spends that open's budget (shared by every
	// backfill, see openBudget). Later opens fill fact_message, one rowid
	// per open.
	for i, want := range [][]string{{}, {}, {"m1"}, {"m1", "m2"}} {
		s := open()
		if got := messageRows(t, s); !reflect.DeepEqual(got, want) {
			t.Errorf("open %d: fact_message rows = %v, want %v", i+1, got, want)
		}
		s.Close()
	}
	s = open()
	defer s.Close()
	if missing, pending, err := factMessageState(s.db); err != nil || missing || pending {
		t.Errorf("fact_message backfill unfinished: %v, %v, %v", missing, pending, err)
	}
}

// A REPLACE conflict frees a rowid without the delete trigger; the fact
// that reuses it must not inherit the old fact's message row. A numeric
// session_id is not a session, as in fact_session.
func TestFactMessage_RowidReuseAndNumericSession(t *testing.T) {
	s := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO facts(rowid, id, content, source, timestamp, metadata) VALUES
			(1, 'a', 'a', 'tool', '2026-03-01T09:00:00Z', '{"session_id":"S","message_id":"m1"}')`,
		`INSERT OR REPLACE INTO facts(rowid, id, content, source, timestamp, metadata) VALUES
			(1, 'b', 'b', 'tool', '2026-03-01T09:01:00Z', '{}')`,
		`INSERT INTO facts(id, content, source, timestamp, metadata) VALUES
			('n', 'n', 'tool', '2026-03-01T09:02:00Z', '{"session_id":5,"message_id":"m2"}')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if got := messageRows(t, s); len(got) != 0 {
		t.Errorf("fact_message rows = %v, want none", got)
	}
}

// dropFactMessage removes fact_message and everything that goes with it,
// leaving s as a store from before it existed.
func dropFactMessage(t *testing.T, s *FactStore) {
	t.Helper()
	for _, q := range []string{`DROP TRIGGER fact_message_ai`, `DROP TRIGGER fact_message_ad`,
		`DROP TRIGGER fact_message_au`, `DROP TABLE fact_message`, `DROP TABLE fact_message_backfill`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// storeWithPendingMessageBackfill returns the directory of a closed store
// holding n facts with message ids, m1 to mn, with fact_message dropped,
// and fact_session too when session is set, so the next open backfills.
func storeWithPendingMessageBackfill(t *testing.T, n int, session bool) (dir string, want []string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		id := fmt.Sprintf("m%d", i+1)
		addMsgFact(t, s, id, types.SourceTool, i, types.MetaMessageID, id)
		want = append(want, id)
	}
	dropFactMessage(t, s)
	if session {
		dropFactSession(t, s)
	}
	s.Close()
	return dir, want
}

// The background build's finisher completes the fact_message backfill a
// budgeted open only began, rather than leaving it to many more opens,
// and reports its progress in SessionBackfillLeft.
func TestFinishSessionBackfill_CompletesFactMessage(t *testing.T) {
	pace(t, 1, 0, 0) // one batch of one rowid per open, and per finisher batch
	dir, want := storeWithPendingMessageBackfill(t, 5, false)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := messageRows(t, s); !reflect.DeepEqual(got, []string{"m1"}) {
		t.Fatalf("rows after one budgeted open = %v, want [m1]", got)
	}
	if left, err := s.SessionBackfillLeft(); err != nil || left != 4 {
		t.Fatalf("SessionBackfillLeft = %d, %v; want the 4 fact_message rowids left", left, err)
	}
	var lefts []int
	ok, err := s.FinishSessionBackfill(context.Background(), time.Second, func(left int) { lefts = append(lefts, left) })
	if err != nil || !ok {
		t.Fatalf("FinishSessionBackfill = %v, %v; want done", ok, err)
	}
	if !reflect.DeepEqual(lefts, []int{3, 2, 1, 0}) {
		t.Errorf("progress = %v, want [3 2 1 0], one per batch", lefts)
	}
	if got := messageRows(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("fact_message rows = %v, want %v", got, want)
	}
	if missing, pending, err := factMessageState(s.db); err != nil || missing || pending {
		t.Errorf("fact_message backfill unfinished: %v, %v, %v", missing, pending, err)
	}
}

// With both backfills unfinished, the finisher runs fact_session to the
// end first, then fact_message, the order the opens keep, and counts both
// in its progress.
func TestFinishSessionBackfill_SessionThenMessage(t *testing.T) {
	pace(t, 1, 0, 0)
	dir, want := storeWithPendingMessageBackfill(t, 3, true)
	s, err := Open(dir) // one fact_session rowid; fact_message waits
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := messageRows(t, s); len(got) != 0 {
		t.Fatalf("fact_message rows before fact_session finished = %v, want none", got)
	}
	if left, err := s.SessionBackfillLeft(); err != nil || left != 2+3 {
		t.Fatalf("SessionBackfillLeft = %d, %v; want 2 fact_session + 3 fact_message rowids", left, err)
	}
	var lefts []int
	ok, err := s.FinishSessionBackfill(context.Background(), time.Second, func(left int) {
		lefts = append(lefts, left)
		_, sessionPending, err := factSessionState(s.db)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(messageRows(t, s)); sessionPending && n > 0 {
			t.Errorf("after batch %d: %d fact_message rows while fact_session is unfinished", len(lefts), n)
		}
	})
	if err != nil || !ok {
		t.Fatalf("FinishSessionBackfill = %v, %v; want done", ok, err)
	}
	if !reflect.DeepEqual(lefts, []int{4, 3, 2, 1, 0}) {
		t.Errorf("progress = %v, want [4 3 2 1 0]", lefts)
	}
	if got := sessionRows(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("fact_session rows = %v, want %v", got, want)
	}
	if got := messageRows(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("fact_message rows = %v, want %v", got, want)
	}
}

// A finisher cancelled partway keeps fact_message's resume point, and a
// later one, in another process, picks up from it.
func TestFinishSessionBackfill_MessageResumesAfterCancel(t *testing.T) {
	pace(t, 1, 0, 0)
	dir, want := storeWithPendingMessageBackfill(t, 5, false)
	s, err := Open(dir) // m1
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	batches := 0
	ok, err := s.FinishSessionBackfill(ctx, time.Second, func(int) {
		if batches++; batches == 2 {
			cancel()
		}
	})
	if err != nil || ok {
		t.Fatalf("cancelled FinishSessionBackfill = %v, %v; want not done, no error", ok, err)
	}
	if got := messageRows(t, s); !reflect.DeepEqual(got, want[:3]) {
		t.Fatalf("rows after cancel = %v, want %v", got, want[:3])
	}
	if _, pending, err := factMessageState(s.db); err != nil || !pending {
		t.Fatalf("resume point after cancel: pending %v, %v; want kept", pending, err)
	}
	s.Close()

	var sizes []int64
	factSessionBatchHook = func(size int64) error { sizes = append(sizes, size); return nil }
	t.Cleanup(func() { factSessionBatchHook = nil })
	if s, err = Open(dir); err != nil { // m4
		t.Fatal(err)
	}
	defer s.Close()
	ok, err = s.FinishSessionBackfill(context.Background(), time.Second, nil)
	if err != nil || !ok {
		t.Fatalf("resumed FinishSessionBackfill = %v, %v; want done", ok, err)
	}
	if len(sizes) != 2 {
		t.Errorf("batches after the cancel = %d, want 2 (one by the open, one by the finisher): it resumed, not restarted", len(sizes))
	}
	if got := messageRows(t, s); !reflect.DeepEqual(got, want) {
		t.Errorf("fact_message rows = %v, want %v", got, want)
	}
}

// On a store with both backfills done, the finisher runs no batch and
// reports done at once.
func TestFinishSessionBackfill_NoOpWhenDone(t *testing.T) {
	s := newTestStore(t)
	buildTree(t, s)
	before := messageRows(t, s)
	batches := 0
	factSessionBatchHook = func(int64) error { batches++; return nil }
	t.Cleanup(func() { factSessionBatchHook = nil })
	var lefts []int
	ok, err := s.FinishSessionBackfill(context.Background(), time.Second, func(left int) { lefts = append(lefts, left) })
	if err != nil || !ok {
		t.Fatalf("FinishSessionBackfill = %v, %v; want done", ok, err)
	}
	if batches != 0 {
		t.Errorf("batches = %d, want none", batches)
	}
	if !reflect.DeepEqual(lefts, []int{0}) {
		t.Errorf("progress = %v, want [0]", lefts)
	}
	if got := messageRows(t, s); !reflect.DeepEqual(got, before) {
		t.Errorf("fact_message rows = %v, want unchanged %v", got, before)
	}
	if left, err := s.SessionBackfillLeft(); err != nil || left != 0 {
		t.Errorf("SessionBackfillLeft = %d, %v; want 0", left, err)
	}
}

// A fact after the session's first that names no parent (a walk stopped
// short) counts as a miss, not an exemption; each session's first fact is
// left out.
func TestTreeCoverage_OnlySessionFirstExempt(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addMsgFact(t, s, "p1", types.SourceUser, 0, types.MetaPromptHash, "h1")
	addMsgFact(t, s, "r1", types.SourceLLM, 1, types.MetaReplyHash, "h2", types.MetaParentFactID, "p1")
	addMsgFact(t, s, "p2", types.SourceUser, 2, types.MetaPromptHash, "h3") // after a compaction: no parent
	if n, p, err := s.TreeCoverage(); err != nil || n != 2 || p != 1 {
		t.Errorf("TreeCoverage = %d, %d, %v; want 2, 1", n, p, err)
	}
}

// A reply fact has no message_id (its entry is written after its Stop
// hook); the next prompt finds it by the hash of its text.
func TestFactForParent_ReplyHash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	addMsgFact(t, s, "p1", types.SourceUser, 0, types.MetaPromptHash, "hp")
	addMsgFact(t, s, "r1", types.SourceLLM, 1, types.MetaReplyHash, "hr", types.MetaParentFactID, "p1")
	addMsgFact(t, s, "r0", types.SourceUser, 2, types.MetaPromptHash, "hr") // a prompt with the same hash
	addMsgFact(t, s, "g1", types.SourceLLM, 3, types.MetaPromptHash, "hg")  // a prompt another agent wrote
	s.Close()
	if got := FactForParent(dir, "S", "", nil, "hg", ""); got != "g1" {
		t.Errorf("FactForParent(agent prompt hash) = %q, want g1", got)
	}
	if got := FactForParent(dir, "S", "", nil, "", "hg"); got != "" {
		t.Errorf("FactForParent(reply hash of a prompt) = %q, want none", got)
	}
	if got := FactForParent(dir, "S", "a9", nil, "", "hr"); got != "r1" {
		t.Errorf("FactForParent(reply hash) = %q, want r1", got)
	}
	if got := FactForParent(dir, "S", "", nil, "hr", ""); got != "r0" {
		t.Errorf("FactForParent(prompt hash) = %q, want r0", got)
	}
	if got := FactForParent(dir, "T", "", nil, "", "hr"); got != "" {
		t.Errorf("FactForParent(other session) = %q, want none", got)
	}
}
