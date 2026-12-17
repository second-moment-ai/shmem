package mcpserver

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/usagerec"
)

// MetaKeyReadID is the CallToolResult _meta key carrying the id of the
// activity_log row a read was recorded under. It rides in _meta, not in the
// text, so the answer the model sees is unchanged.
const MetaKeyReadID = "shmem/readId"

// usageDir is the store directory whose usage log records a request's
// reads and serves its session line: the requester's own, also when the
// request targets another account's project.
func usageDir(scope RequestScope) string {
	if scope.CrossUser {
		return filepath.Join(accountRoot(scope), "db")
	}
	p, err := GetDBPathScoped(scope)
	if err != nil {
		return ""
	}
	return p
}

// newMCPRead starts the usage columns for an ask_memory or recall_memory
// call, after permission resolution has settled scope. The session id is
// the client's own when it gives one (Claude Code's spawn-time env var on
// a stdio server, Codex's _meta anywhere); the tool-use id, when the
// request's _meta carries one, lets the PostToolUse hook attribute the
// read to the agent's current session later.
func newMCPRead(client mcpClient, scope RequestScope, kind, tool string) *usage.Read {
	if !usage.Enabled() {
		return nil
	}
	reader := readerIdentity(scope)
	r := &usage.Read{
		ID:             usage.NewReadID(),
		Time:           time.Now(),
		Kind:           kind,
		Surface:        usage.SurfaceMCP,
		Agent:          usagerec.AgentLabel(client.name, reader.Agent),
		RequesterUser:  reader.User,
		RequesterAgent: reader.Agent,
		CrossUser:      scope.CrossUser,
		ToolUseID:      usage.ToolUseIDFromMeta(client.meta),
	}
	if id := clientSession(client); id != "" {
		r.SessionID, r.SessionSource = id, usage.SessionClient
	}
	if stdioTransport.Load() {
		if root := client.workspaceRoot(); root != "" {
			r.CwdHash = usage.HashCwd(root)
			_, r.Branch = stamps.GitNow(root)
		}
	}
	usage.DebugMetaKeys(accountRoot(scope), tool, client.meta)
	return r
}

// logRead writes a read's activity_log row when the read returns.
//
// A read of the caller's own store is one row there, carrying rec's usage
// columns (see store.FactStore.LogRead). A cross-user read keeps the two
// apart: the store it read gets the plain row it has always had (kind,
// status, requester), and the usage row, with the requester's session,
// cwd hash and tool-use id, goes to the requester's own store (usageDir),
// so it counts in their stats and never lands in another account's store.
func logRead(st *store.FactStore, scope RequestScope, kind, status string, reader types.CallerIdentity, rec *usage.Read) {
	if !scope.CrossUser || rec == nil || rec.ID == "" {
		_ = st.LogRead(kind, status, reader.User, reader.Agent, rec)
		return
	}
	_ = st.LogActivityWithStatus(kind, status, reader.User, reader.Agent)
	usage.RecordRead(usageDir(scope), rec, usage.RowAt(kind, status, time.Now()).WithCaller(reader.User, reader.Agent))
}

// logReadRetrievals writes the retrievals rows of the facts a read
// returned: with rec's usage columns for a read of the caller's own store
// (see store.FactStore.LogReadRetrievals), and as the plain rows they have
// always been for a cross-user read, whose usage row lives in the
// requester's store (see logRead).
func logReadRetrievals(st *store.FactStore, scope RequestScope, kind string, factIDs []string, query string, reader types.CallerIdentity, rec *usage.Read) {
	if scope.CrossUser {
		_ = st.LogRetrievals(kind, factIDs, query, reader.User, reader.Agent)
		return
	}
	_ = st.LogReadRetrievals(kind, factIDs, query, reader.User, reader.Agent, rec)
}

// finishMCPRead returns the _meta for a read's tool result: the id its
// activity_log row was written under (askMemory and recallMemory write
// it, with its total time and status, as they return).
func finishMCPRead(r *usage.Read) mcp.Meta {
	if r == nil {
		return nil
	}
	return mcp.Meta{MetaKeyReadID: r.ID}
}

// clientSession is the agent session an MCP client names, or "". Claude
// Code's id comes from this process's environment, which only describes
// the caller when the server is its own stdio child.
func clientSession(client mcpClient) string {
	if !stdioTransport.Load() && client.name == clientClaudeCode {
		return ""
	}
	return client.sessionID()
}

// sessionUsageBlock is the stats operation's "This session" line from the
// usage log, for a local caller that names its session (ops.Caller's
// Session); "" otherwise, or when nothing was recorded.
func sessionUsageBlock(scope RequestScope, sessionID string) string {
	if sessionID == "" || scope.User != "" || scope.CrossUser {
		return ""
	}
	return sessionUsageLine(usageDir(scope), sessionID)
}

func sessionUsageLine(dir, sessionID string) string {
	if dir == "" {
		return ""
	}
	s, err := usage.LoadSummary(dir, usage.Filter{SessionID: sessionID})
	if err != nil || (s.Saved+s.Skipped+s.Failed+s.Reads()) == 0 {
		return ""
	}
	skipped, _, _ := s.UserSkips()
	// As in the status line and stats, the used count shows only once a
	// cited ask has a verdict, so a 0 never stands for "not judged yet".
	used := ""
	if s.UptakeVerdicts() > 0 {
		used = fmt.Sprintf(", %d used", s.AsksUsed)
	}
	return fmt.Sprintf("\n\nThis session: %d saved, %d skipped, %d failed captures; %d asks (%d cited%s), %d recalls",
		s.Saved, skipped, s.Failed, s.Asks, s.AsksCited, used, s.Recalls)
}
