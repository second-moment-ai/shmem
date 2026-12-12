package mcpserver

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// usageSession is an in-memory client that introduces itself as Claude
// Code, with the session and project directory Claude Code passes a stdio
// server.
func usageSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	t.Setenv("SHMEM_USAGE", "on")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHMEM_ROOT", t.TempDir())
	isolateProjectEnv(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-spawn")
	t.Setenv("CLAUDE_PROJECT_DIR", t.TempDir())
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := NewServer(newTestLLM(), "test", false).Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func usageReads(t *testing.T) []usage.Read {
	t.Helper()
	d, err := usage.OpenReadOnly(projects.GetActiveDBPath())
	if err != nil {
		t.Fatalf("open usage log: %v", err)
	}
	defer d.Close()
	reads, err := d.RecentReads(10)
	if err != nil {
		t.Fatal(err)
	}
	return reads
}

// logQuery runs a count against the active store's shmem.db.
func logCount(t *testing.T, q string, args ...any) int {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+usage.Path(projects.GetActiveDBPath())+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A recall_memory call writes one activity_log row carrying its usage
// columns, and one retrievals row per fact returned, with the read's id
// and rank; returns its id in the result's _meta (not in the text); and
// records the tool-use id the request's _meta carried.
func TestRecallMemoryRecordsRead(t *testing.T) {
	cs := usageSession(t)
	// A miss (here, on an empty store) is an abstain, no_facts.
	callText(t, cs, "recall_memory", map[string]any{"query": "burst clamp"})
	if r := usageReads(t)[0]; r.Outcome() != usage.OutcomeAbstain || r.AbstainReason != usage.AbstainNoFacts {
		t.Errorf("miss recorded as %q/%q", r.Outcome(), r.AbstainReason)
	}

	callText(t, cs, "add_memory", map[string]any{"content": "The burst clamp broke because the limiter reset on deploy.", "source": "user"})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Meta:      mcp.Meta{"claudecode/toolUseId": "toolu_recall_1"},
		Name:      "recall_memory",
		Arguments: map[string]any{"query": "burst clamp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.Meta[MetaKeyReadID].(string)
	if id == "" {
		t.Fatalf("no %s in result _meta: %v", MetaKeyReadID, res.Meta)
	}
	reads := usageReads(t)
	if len(reads) != 2 {
		t.Fatalf("reads = %d, want 2", len(reads))
	}
	r := reads[0]
	if r.ID != id || r.Kind != usage.KindRecall || r.Surface != usage.SurfaceMCP || r.Outcome() != usage.OutcomeOK ||
		r.Status != "succeeded" {
		t.Errorf("row = %+v", r)
	}
	if r.SessionID != "sess-spawn" || r.SessionSource != usage.SessionClient {
		t.Errorf("session = %q/%q", r.SessionID, r.SessionSource)
	}
	if r.ToolUseID != "toolu_recall_1" || r.NRetrieved != 1 || r.CwdHash == "" || r.TotalMs < 0 {
		t.Errorf("row = %+v", r)
	}
	// One activity_log row per read, as before the usage log; the
	// retrievals row carries the read's id and the fact's rank.
	if n := logCount(t, `SELECT count(*) FROM activity_log WHERE event_type = 'recall'`); n != 2 {
		t.Errorf("recall rows = %d, want 2", n)
	}
	if n := logCount(t, `SELECT count(*) FROM retrievals WHERE read_id = ? AND rank = 1 AND cited = 0 AND query_string = 'burst clamp'`, id); n != 1 {
		t.Errorf("retrievals rows for the read = %d, want 1", n)
	}

}

// An ask_memory call records its citations, the model, and an ok outcome;
// the answer text is unchanged.
func TestAskMemoryRecordsReadAndCites(t *testing.T) {
	cs := usageSession(t)
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	callText(t, cs, "add_memory", map[string]any{"content": "The burst clamp broke because the limiter reset on deploy.", "source": "user"})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_memory", Arguments: map[string]any{"question": "what broke the burst clamp?"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Meta[MetaKeyReadID] == nil {
		t.Fatal("no read id in _meta")
	}
	r := usageReads(t)[0]
	if r.Kind != usage.KindAsk || r.Outcome() != usage.OutcomeOK || r.NCited != 1 || len(r.Cites) != 1 || r.Cites[0].Origin != usage.OriginSelf {
		t.Errorf("row = %+v", r)
	}
	if n := logCount(t, `SELECT count(*) FROM activity_log WHERE event_type = 'ask'`); n != 1 {
		t.Errorf("ask rows = %d, want 1", n)
	}
	if n := logCount(t, `SELECT count(*) FROM retrievals WHERE read_id = ? AND cited = 1 AND rank IS NOT NULL AND origin = 'self'`, r.ID); n != 1 {
		t.Errorf("cited retrievals rows = %d, want 1", n)
	}
	if r.RetrievalMs == nil || r.SynthesisMs == nil || r.Model == "" {
		t.Errorf("timings/model missing: %+v", r)
	}
}

// With SHMEM_USAGE=off the read writes its plain activity_log row, as
// before the usage log, with no usage columns, and the result carries no
// id.
func TestReadsNotRecordedWhenOff(t *testing.T) {
	cs := usageSession(t)
	t.Setenv("SHMEM_USAGE", "off")
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "recall_memory", Arguments: map[string]any{"query": "anything"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Meta[MetaKeyReadID] != nil {
		t.Error("read id returned with usage off")
	}
	if n := logCount(t, `SELECT count(*) FROM activity_log WHERE event_type = 'recall' AND read_id IS NULL AND surface = ''`); n != 1 {
		t.Errorf("plain recall rows = %d, want 1", n)
	}
	if n := logCount(t, `SELECT count(*) FROM activity_log WHERE read_id IS NOT NULL`); n != 0 {
		t.Errorf("rows with usage columns = %d with usage off", n)
	}
}

// countIn runs a count against the shmem.db of store directory dir.
func countIn(t *testing.T, dir, q string, args ...any) int {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+usage.Path(dir)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// A cross-user read logs the requester's usage row (session, cwd hash,
// tool-use id, sessions upsert) in the requester's own store, and leaves
// the owner's store the plain activity_log and retrievals rows it has
// always had, with nothing of the requester's session.
func TestCrossUserReadLogsUsageInRequesterStore(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	isolateProjectEnv(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	// No account registry: the requester's root is the server's.
	userRegistry.Store(nil)
	t.Cleanup(func() { userRegistry.Store(nil) })
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	l := newTestLLM()

	ownerDir := projects.GetActiveDBPath()
	requesterDir := filepath.Join(projects.GetShmemRoot(), "db")
	st, err := store.Open(filepath.Join(requesterDir, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	owner := RequestScope{User: "alice", Project: "team"}
	if _, err := AddMemoryFull(l, owner, "the quokka rollout waits on the billing freeze", "user",
		types.CallerIdentity{User: "alice"}, nil, "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	bob := RequestScope{Owner: "alice", User: "bob", CrossUser: true, Project: "team",
		Reader: types.CallerIdentity{User: "bob", Agent: "claude-code"}}
	newRec := func(kind, toolUse string) *usage.Read {
		return &usage.Read{ID: usage.NewReadID(), Time: time.Now(), Kind: kind, Surface: usage.SurfaceMCP,
			CrossUser: true, SessionID: "bob-sess", SessionSource: usage.SessionClient,
			ToolUseID: toolUse, CwdHash: usage.HashCwd("/home/bob/work"), Agent: "claude-code"}
	}
	recall := newRec(usage.KindRecall, "toolu_bob_recall")
	if _, err := recallMemory(recall, l, bob, "quokka rollout", 0, 0, 0, "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	ask := newRec(usage.KindAsk, "toolu_bob_ask")
	if _, _, err := askMemory(ask, l, bob, "what does the quokka rollout wait on?", "", "", ""); err != nil {
		t.Fatal(err)
	}

	// The owner's store: one plain row per read, as before the usage log.
	if n := countIn(t, ownerDir, `SELECT count(*) FROM activity_log
		WHERE event_type IN ('recall', 'ask') AND caller_user = 'bob' AND read_id IS NULL`); n != 2 {
		t.Errorf("owner store: plain read rows = %d, want 2", n)
	}
	for _, q := range []string{
		`SELECT count(*) FROM activity_log WHERE read_id IS NOT NULL OR session_id = 'bob-sess'
			OR tool_use_id LIKE 'toolu_bob%' OR cwd_hash != '' OR cross_user != 0`,
		`SELECT count(*) FROM sessions`,
		`SELECT count(*) FROM retrievals WHERE read_id IS NOT NULL`,
	} {
		if n := countIn(t, ownerDir, q); n != 0 {
			t.Errorf("owner store: %s = %d, want 0", q, n)
		}
	}
	if n := countIn(t, ownerDir, `SELECT count(*) FROM retrievals WHERE event_type = 'recall' AND caller_user = 'bob'`); n != 1 {
		t.Errorf("owner store: plain recall retrievals = %d, want 1", n)
	}

	// The requester's store: the usage rows, with the session.
	for _, r := range []*usage.Read{recall, ask} {
		if n := countIn(t, requesterDir, `SELECT count(*) FROM activity_log WHERE read_id = ? AND cross_user = 1
			AND session_id = 'bob-sess' AND tool_use_id = ? AND caller_user = 'bob' AND status = 'succeeded'`,
			r.ID, r.ToolUseID); n != 1 {
			t.Errorf("requester store: %s rows = %d, want 1", r.Kind, n)
		}
	}
	if n := countIn(t, requesterDir, `SELECT count(*) FROM sessions WHERE session_id = 'bob-sess'`); n != 1 {
		t.Errorf("requester store: session rows = %d, want 1", n)
	}
	s, err := usage.LoadSummary(requesterDir, usage.Filter{SessionID: "bob-sess"})
	if err != nil || s.Asks != 1 || s.Recalls != 1 {
		t.Errorf("requester stats = %+v, %v; want 1 ask, 1 recall", s, err)
	}
}
