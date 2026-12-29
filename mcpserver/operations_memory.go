package mcpserver

import (
	"context"
	"errors"
	"github.com/second-moment-ai/shmem/internal/usage"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The memory operations: storing, finding, answering from and deleting
// facts, and describing the store. They serve an authenticated caller
// over either transport, and a local stdio server's own user (an
// unauthenticated caller, scoped to this machine's store) over MCP, as
// the tools always have.

func init() {
	for _, op := range []ops.Handler{opMemoriesAdd, opMemoriesAsk, opMemoriesRecall, opMemoriesDelete, opMemoriesStats, opMemoriesSources} {
		operations.Add(op)
	}
	for tool, names := range map[string][]string{
		"add_memory":    {"memories.add"},
		"ask_memory":    {"memories.ask"},
		"recall_memory": {"memories.recall"},
		"delete_memory": {"memories.delete"},
		"get_stats":     {"memories.stats"},
		"list_sources":  {"memories.sources"},
	} {
		toolOperations[tool] = names
	}
}

// memoryLLM is the LLM the memory operations run with: the server's,
// set when the memory tools register.
var memoryLLM atomic.Pointer[llm.LLM]

func memLLM() llm.LLM {
	if l := memoryLLM.Load(); l != nil {
		return *l
	}
	return llm.NewMockLLM()
}

// mcpCall is what an MCP tool call brings to an operation beyond its
// caller: the client, whose handshake and request metadata stamp what it
// writes, and a hook run before a read (a local replica's pull). The
// operation records the scope it ran in, after permission checks, for
// the tool's notices. An HTTP request carries none of it.
type mcpCall struct {
	client     mcpClient
	beforeRead func(RequestScope)
	scope      RequestScope
	// mcp marks a call that came over MCP; read is the usage row an
	// ask or recall it made records (nil when the usage log is off).
	mcp  bool
	read *usage.Read
	// near is the project an ask came from (remotedb.NearProjectMeta).
	near string
	// replicated marks a write that replicates a fact already stored
	// (addReplicateTools), whose metadata may carry shmem's stamped and
	// reserved keys (types/metakeys.go).
	replicated bool
}

type mcpCallKey struct{}

// withMCPCall is ctx carrying request's mcpCall, which the tool reads
// back after the operation ran.
func withMCPCall(ctx context.Context, request *mcp.CallToolRequest) (context.Context, *mcpCall) {
	call := &mcpCall{client: clientOf(request), beforeRead: syncBeforeRead, mcp: true}
	if request != nil && request.Params != nil {
		if near, _ := request.Params.GetMeta()[remotedb.NearProjectMeta].(string); isProjectTag(near) {
			call.near = near
		}
	}
	return context.WithValue(ctx, mcpCallKey{}, call), call
}

// mcpCallOf is ctx's mcpCall, or a zero one for a call from another
// transport.
func mcpCallOf(ctx context.Context) *mcpCall {
	if call, ok := ctx.Value(mcpCallKey{}).(*mcpCall); ok {
		return call
	}
	return &mcpCall{}
}

// startRead is the usage row for an ask or recall this call makes in
// scope, kept on the call so the tool can return its read id; nil for a
// call from another transport, whose read is logged without the MCP
// client's session and tool-use id.
func (call *mcpCall) startRead(scope RequestScope, kind, tool string) *usage.Read {
	if !call.mcp {
		return nil
	}
	call.read = newMCPRead(call.client, scope, kind, tool)
	return call.read
}

// identityOf is the author identity a caller writes and reads as: the
// account and agent for an authenticated caller, else this process's
// identity (a local server's user) under the caller's agent label.
// It is callerFromRequest's answer, rebuilt from the Caller.
func identityOf(c ops.Caller) types.CallerIdentity {
	if c.User != "" {
		return types.CallerIdentity{User: c.User, Agent: c.Agent}
	}
	id := GetCallerIdentity()
	id.Agent = c.Agent
	return id
}

// memoryScope is the scope a memory operation runs in on project,
// checked for perm. A read also records who's reading and runs the
// transport's pre-read hook.
func memoryScope(ctx context.Context, c ops.Caller, project string, meta types.MetaFilter, perm string) (RequestScope, error) {
	scope := scopeOf(c)
	scope.Project = project
	scope.Meta = meta
	read := perm == permissions.PermRead
	if read {
		scope.Reader = identityOf(c)
	}
	if err := checkPermission(&scope, perm); err != nil {
		return scope, classifyMemory(err)
	}
	call := mcpCallOf(ctx)
	call.scope = scope
	if read && call.beforeRead != nil {
		call.beforeRead(scope)
	}
	return scope, nil
}

// classifyMemory is classify with the memory operations' own input and
// permission errors.
func classifyMemory(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errBadTimeRef), errors.Is(err, errEmptyFact), errors.Is(err, errInvalidFactID),
		errors.Is(err, errNoFactIDs), errors.Is(err, types.ErrFactTooLarge), errors.Is(err, types.ErrReservedMetaKey):
		return ops.Wrap(ops.Invalid, err)
	case errors.Is(err, permissions.ErrPermissionDenied), errors.Is(err, errOutOfScope):
		return ops.Wrap(ops.Forbidden, err)
	}
	return classify(err)
}

// MemoryResult is a memory operation's result as text, as the tools
// have always answered.
type MemoryResult struct {
	Result string `json:"result"`
}

// --- memories.add ---

var opMemoriesAdd = &ops.Op[AddInput, MemoryResult]{
	Info: ops.Info{Name: "memories.add", Summary: "Store one fact.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/memories"}},
	Run: func(ctx context.Context, c ops.Caller, in AddInput) (MemoryResult, error) {
		scope, err := memoryScope(ctx, c, in.Project, types.MetaFilter{}, permissions.PermWrite)
		if err != nil {
			return MemoryResult{}, err
		}
		// The metadata key registry (types/metakeys.go) applies to a
		// caller's write, with or without a dedup_key: shmem's stamped
		// keys are dropped and its reserved keys and values refused. Only
		// replication (replicate_memory, and older clients' sync pushes;
		// see legacySyncPush) brings them with the fact it copies. The
		// HTTP API's POST /v1/memories is never replication.
		if !mcpCallOf(ctx).replicated {
			checked, err := types.CheckClientMeta(in.Metadata)
			if err != nil {
				return MemoryResult{}, classifyMemory(err)
			}
			in.Metadata = checked
		}
		meta := writeStamps(mcpCallOf(ctx).client, in.Metadata, in.AppProject, in.Project)
		source := in.Source
		if source == "" {
			source = "user"
			// A note the agent wrote, not something the person typed
			// (capture hooks always name their source): marked so a
			// share scan never takes it for the person's request.
			if meta == nil {
				meta = map[string]string{}
			}
			if meta["capture"] == "" {
				meta["capture"] = "add_memory"
			}
		}
		// A bad timestamp falls back to server-now rather than rejecting
		// the write: pending-queue replay should never fail on a
		// timestamp quirk.
		var ts time.Time
		if in.Timestamp != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, in.Timestamp); err == nil {
				ts = parsed
			}
		}
		result, err := AddMemoryFull(memLLM(), scope, in.Content, source, identityOf(c), meta, in.ID, in.DedupKey, ts)
		if err != nil {
			return MemoryResult{}, classifyMemory(err)
		}
		// The server's share sweep runs after writes.
		noteWrite(scope)
		return MemoryResult{Result: result}, nil
	},
}

// --- memories.ask ---

// AskResult is a synthesized answer: its structured form, and the text
// the ask tool answers with (Sources listed).
type AskResult struct {
	AskOutput
	Text string `json:"-"`
}

var opMemoriesAsk = &ops.Op[AskInput, AskResult]{
	Info: ops.Info{Name: "memories.ask", Summary: "A grounded answer from memory, citing the facts it uses. Long-running: it makes LLM calls.",
		Kind: ops.Read, HTTP: ops.Route{Method: "POST", Path: "/v1/ask"}},
	Run: func(ctx context.Context, c ops.Caller, in AskInput) (AskResult, error) {
		meta, err := ParseMetaFilter(in.Metadata)
		if err != nil {
			return AskResult{}, ops.Wrap(ops.Invalid, err)
		}
		scope, err := memoryScope(ctx, c, in.Project, meta, permissions.PermRead)
		if err != nil {
			return AskResult{}, err
		}
		scope.Near = mcpCallOf(ctx).near
		text, out, err := askMemory(mcpCallOf(ctx).startRead(scope, usage.KindAsk, "ask_memory"), memLLM(), scope, in.Question, in.Now, in.CallerUser, in.CallerAgent)
		if err != nil {
			return AskResult{}, classifyMemory(err)
		}
		return AskResult{AskOutput: out, Text: text}, nil
	},
}

// --- memories.recall ---

var opMemoriesRecall = &ops.Op[RecallInput, MemoryResult]{
	Info: ops.Info{Name: "memories.recall", Summary: "Raw facts ranked by relevance to a query. Long-running on a large store.",
		Kind: ops.Read, HTTP: ops.Route{Method: "POST", Path: "/v1/recall"}},
	Run: func(ctx context.Context, c ops.Caller, in RecallInput) (MemoryResult, error) {
		meta, err := ParseMetaFilter(in.Metadata)
		if err != nil {
			return MemoryResult{}, ops.Wrap(ops.Invalid, err)
		}
		scope, err := memoryScope(ctx, c, in.Project, meta, permissions.PermRead)
		if err != nil {
			return MemoryResult{}, err
		}
		result, err := recallMemory(mcpCallOf(ctx).startRead(scope, usage.KindRecall, "recall_memory"), memLLM(), scope, in.Query, in.MaxFacts, in.TokenBudget, in.MaxFactTokens, in.Since, in.Before, in.CallerUser, in.CallerAgent)
		if err != nil {
			return MemoryResult{}, classifyMemory(err)
		}
		return MemoryResult{Result: result}, nil
	},
}

// --- memories.delete ---

var opMemoriesDelete = &ops.Op[DeleteInput, MemoryResult]{
	Info: ops.Info{Name: "memories.delete", Summary: "Delete facts, retracting them from every shared space the caller can write.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/memories/delete"}},
	Run: func(ctx context.Context, c ops.Caller, in DeleteInput) (MemoryResult, error) {
		scope, err := memoryScope(ctx, c, in.Project, types.MetaFilter{}, permissions.PermWrite)
		if err != nil {
			return MemoryResult{}, err
		}
		var result string
		if scope.User == "" {
			result, err = deleteLocal(scope, in.FactIDs, c.Agent)
		} else {
			// Authenticated callers delete server-side; DeleteMemory
			// retracts from the shared projects the caller can write.
			result, err = DeleteMemory(memLLM(), scope, in.FactIDs)
		}
		if err != nil {
			return MemoryResult{}, classifyMemory(err)
		}
		return MemoryResult{Result: result}, nil
	},
}

// --- memories.stats and memories.sources ---

type memoryProjectIn struct {
	Project string `query:"project" json:"project,omitempty"`
}

var opMemoriesStats = &ops.Op[memoryProjectIn, MemoryResult]{
	Info: ops.Info{Name: "memories.stats", Summary: "Fact count, index sizes and storage details.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/stats"}},
	Run: func(ctx context.Context, c ops.Caller, in memoryProjectIn) (MemoryResult, error) {
		scope, err := memoryProjectScope(c, in.Project)
		if err != nil {
			return MemoryResult{}, err
		}
		result, err := GetStats(memLLM(), scope)
		if err != nil {
			return MemoryResult{}, classifyMemory(err)
		}
		// The session line reads the caller's own usage log, whichever
		// project the stats are for.
		return MemoryResult{Result: result + sessionUsageBlock(scopeOf(c), c.Session)}, nil
	},
}

var opMemoriesSources = &ops.Op[memoryProjectIn, MemoryResult]{
	Info: ops.Info{Name: "memories.sources", Summary: "Stored facts counted by origin: user, LLM, tool.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/sources"}},
	Run: func(ctx context.Context, c ops.Caller, in memoryProjectIn) (MemoryResult, error) {
		scope, err := memoryProjectScope(c, in.Project)
		if err != nil {
			return MemoryResult{}, err
		}
		result, err := ListSources(memLLM(), scope)
		return MemoryResult{Result: result}, classifyMemory(err)
	},
}

// memoryProjectScope is the read scope of the store-wide descriptions:
// unlike recall, they don't record a reader or pull first.
func memoryProjectScope(c ops.Caller, project string) (RequestScope, error) {
	scope := scopeOf(c)
	scope.Project = project
	if err := checkPermission(&scope, permissions.PermRead); err != nil {
		return scope, classifyMemory(err)
	}
	return scope, nil
}
