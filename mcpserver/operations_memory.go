package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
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
	// surface names the usage-log surface of a call that came from a
	// page on this machine (LocalAPI), whose reads get a usage row too.
	surface string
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
	switch {
	case call.mcp:
		call.read = newMCPRead(call.client, scope, kind, tool)
	case call.surface != "" && usage.Enabled():
		reader := readerIdentity(scope)
		call.read = &usage.Read{ID: usage.NewReadID(), Time: time.Now(), Kind: kind, Surface: call.surface,
			Agent: reader.Agent, RequesterUser: reader.User, RequesterAgent: reader.Agent, CrossUser: scope.CrossUser}
	}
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

// errProjectAndAll refuses a read asked to cover one project and all of
// them.
var errProjectAndAll = ops.Errorf(ops.Invalid, "give project or all_projects, not both")

// classifyMemory is classify with the memory operations' own input and
// permission errors.
func classifyMemory(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errBadTimeRef), errors.Is(err, errEmptyFact), errors.Is(err, errInvalidFactID), errors.Is(err, errDeleteFilter),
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
		if in.AllProjects && in.Project != "" {
			return AskResult{}, errProjectAndAll
		}
		scope, err := memoryScope(ctx, c, in.Project, meta, permissions.PermRead)
		if err != nil {
			return AskResult{}, err
		}
		scope.Near = mcpCallOf(ctx).near
		scope.AllProjects = in.AllProjects
		rec := mcpCallOf(ctx).startRead(scope, usage.KindAsk, "ask_memory")
		text, out, err := askMemory(rec, memLLM(), scope, in.Question, in.Now, in.CallerUser, in.CallerAgent)
		if err != nil {
			return AskResult{}, classifyMemory(err)
		}
		if rec != nil {
			out.ReadID = rec.ID
		}
		return AskResult{AskOutput: out, Text: text}, nil
	},
}

// --- memories.recall ---

// RecalledFact is one fact a recall found, whole.
type RecalledFact struct {
	ID          string    `json:"id"`
	Content     string    `json:"content"`
	Source      string    `json:"source"`
	Timestamp   time.Time `json:"timestamp"`
	Project     string    `json:"project,omitempty"`
	CallerUser  string    `json:"caller_user,omitempty"`
	CallerAgent string    `json:"caller_agent,omitempty"`
}

// RecallResult is what a recall found: the text the recall_memory tool
// answers with (each fact cut to max_fact_tokens), and the same facts
// whole, in the same order.
type RecallResult struct {
	Result    string         `json:"result"`
	Facts     []RecalledFact `json:"facts"`
	ElapsedMs int64          `json:"elapsed_ms"`
	// ReadID names this read in the usage log, when it was recorded.
	ReadID string `json:"read_id,omitempty"`
}

var opMemoriesRecall = &ops.Op[RecallInput, RecallResult]{
	Info: ops.Info{Name: "memories.recall", Summary: "Raw facts ranked by relevance to a query, or the latest facts when the query is empty. Long-running on a large store.",
		Kind: ops.Read, HTTP: ops.Route{Method: "POST", Path: "/v1/recall"}},
	Run: func(ctx context.Context, c ops.Caller, in RecallInput) (RecallResult, error) {
		meta, err := ParseMetaFilter(in.Metadata)
		if err != nil {
			return RecallResult{}, ops.Wrap(ops.Invalid, err)
		}
		if in.AllProjects && in.Project != "" {
			return RecallResult{}, errProjectAndAll
		}
		scope, err := memoryScope(ctx, c, in.Project, meta, permissions.PermRead)
		if err != nil {
			return RecallResult{}, err
		}
		scope.AllProjects = in.AllProjects
		rec := mcpCallOf(ctx).startRead(scope, usage.KindRecall, "recall_memory")
		start := time.Now()
		text, facts, err := recallFacts(rec, memLLM(), scope, in.Query, in.MaxFacts, in.TokenBudget, in.MaxFactTokens, in.Since, in.Before, in.CallerUser, in.CallerAgent)
		if err != nil {
			return RecallResult{}, classifyMemory(err)
		}
		out := RecallResult{Result: text, Facts: make([]RecalledFact, 0, len(facts)), ElapsedMs: time.Since(start).Milliseconds()}
		for _, f := range facts {
			// A fact's own project is its oldest membership in the owner's
			// store. Read through a grant, that could name a project the
			// reader was never given, so it is the granted project instead
			// (as fenceForAudience does for get_facts).
			project := f.Project
			if scope.CrossUser {
				project = scope.Project
			}
			out.Facts = append(out.Facts, RecalledFact{ID: string(f.ID), Content: f.Content, Source: string(f.Source),
				Timestamp: f.Timestamp, Project: project, CallerUser: f.CallerUser, CallerAgent: f.CallerAgent})
		}
		if rec != nil {
			out.ReadID = rec.ID
		}
		return out, nil
	},
}

// --- memories.delete ---

// memoriesDeleteIn names the facts to delete: by id, as delete_memory
// does, or every fact a filter matches.
type memoriesDeleteIn struct {
	DeleteInput
	// Before deletes the facts older than this time (as recall's
	// before), in Project when one is given.
	Before string `json:"before,omitempty"`
	// All deletes every fact in Project, which it requires.
	All bool `json:"all,omitempty"`
}

var opMemoriesDelete = &ops.Op[memoriesDeleteIn, DeleteResult]{
	Info: ops.Info{Name: "memories.delete", Summary: "Delete facts by id, or every fact older than a time or in a project, retracting them from every shared space the caller can write.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/memories/delete"}},
	Run: func(ctx context.Context, c ops.Caller, in memoriesDeleteIn) (DeleteResult, error) {
		scope, err := memoryScope(ctx, c, in.Project, types.MetaFilter{}, permissions.PermWrite)
		if err != nil {
			return DeleteResult{}, err
		}
		ids := in.FactIDs
		if in.Before != "" || in.All {
			if ids, err = factsToDelete(scope, in); err != nil {
				return DeleteResult{}, classifyMemory(err)
			}
			if len(ids) == 0 {
				return DeleteResult{Result: "No facts matched."}, nil
			}
		}
		var res DeleteResult
		if scope.User == "" {
			res, err = deleteLocal(scope, ids, c.Agent)
		} else {
			// Authenticated callers delete server-side; deleteMemory
			// retracts from the shared projects the caller can write.
			res, err = deleteMemory(memLLM(), scope, ids)
		}
		return res, classifyMemory(err)
	},
}

// errDeleteFilter refuses a delete whose filter is malformed.
var errDeleteFilter = errors.New("invalid delete filter")

// factsToDelete lists the ids a filter delete matches in the caller's
// own store. Another account's project is refused: a filter there would
// sweep up facts the caller never saw.
func factsToDelete(scope RequestScope, in memoriesDeleteIn) ([]string, error) {
	switch {
	case len(in.FactIDs) > 0:
		return nil, fmt.Errorf("%w: give fact_ids, or before/all, not both", errDeleteFilter)
	case in.Before != "" && in.All:
		return nil, fmt.Errorf("%w: give before or all, not both", errDeleteFilter)
	case in.All && in.Project == "":
		return nil, fmt.Errorf("%w: all needs a project", errDeleteFilter)
	case scope.CrossUser:
		return nil, fmt.Errorf("%w: a project shared by another account is deleted from by fact id", errDeleteFilter)
	}
	memDB, _, release, err := cachedDB(memLLM(), scope)
	if err != nil {
		return nil, err
	}
	defer release()
	var facts []types.Fact
	if in.All {
		facts, err = memDB.Store.AllByFilter(store.FactFilter{Project: scope.Project})
	} else {
		var before time.Time
		if before, err = parseTimeRef(in.Before); err != nil {
			return nil, fmt.Errorf("before: %w", err)
		}
		facts, err = memDB.Store.AllBefore(before, scope.Project)
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(facts))
	for i, f := range facts {
		ids[i] = string(f.ID)
	}
	return ids, nil
}

// --- memories.stats and memories.sources ---

type memoryProjectIn struct {
	Project string `query:"project" json:"project,omitempty"`
}

type memoriesStatsIn struct {
	Project string `query:"project" json:"project,omitempty"`
	// Authors asks for the facts counted by who stored them, and Days
	// for the facts counted by day over that many days. Each reads every
	// fact, so neither is counted unless asked for.
	Authors bool `query:"authors" json:"authors,omitempty"`
	Days    int  `query:"days" json:"days,omitempty"`
}

// StatsResult describes the caller's store: the text the get_stats tool
// answers with, which covers the whole store, and counts for Project
// (the whole store when none is given).
type StatsResult struct {
	Result string `json:"result"`
	Facts  int    `json:"facts"`
	// Authors counts facts by who stored them; Activity, by day. Each is
	// there when asked for.
	Authors  []store.UserStat `json:"authors,omitempty"`
	Activity []store.DayCount `json:"activity,omitempty"`
}

var opMemoriesStats = &ops.Op[memoriesStatsIn, StatsResult]{
	Info: ops.Info{Name: "memories.stats", Summary: "Fact count, index sizes and storage details, with facts counted by author and by day.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/stats"}},
	Run: func(ctx context.Context, c ops.Caller, in memoriesStatsIn) (StatsResult, error) {
		scope, err := memoryProjectScope(c, in.Project)
		if err != nil {
			return StatsResult{}, err
		}
		text, err := GetStats(memLLM(), scope)
		if err != nil {
			return StatsResult{}, classifyMemory(err)
		}
		// The session line reads the caller's own usage log, whichever
		// project the stats are for.
		text += sessionUsageBlock(scopeOf(c), c.Session)
		memDB, _, release, err := cachedDB(memLLM(), scope)
		if err != nil {
			return StatsResult{}, classifyMemory(err)
		}
		defer release()
		if in.Days < 0 || in.Days > 3650 {
			return StatsResult{}, ops.Errorf(ops.Invalid, "days is 1 to 3650")
		}
		out := StatsResult{Result: text}
		bySource, err := memDB.Store.Stats(scope.Project)
		if err != nil {
			return StatsResult{}, classifyMemory(err)
		}
		for _, n := range bySource {
			out.Facts += n
		}
		if in.Authors {
			if out.Authors, err = memDB.Store.UserStats(scope.Project); err != nil {
				return StatsResult{}, classifyMemory(err)
			}
		}
		if in.Days > 0 {
			if out.Activity, err = memDB.Store.FactsByDay(in.Days, scope.Project); err != nil {
				return StatsResult{}, classifyMemory(err)
			}
		}
		return out, nil
	},
}

// SourcesResult counts stored facts by origin: the text the list_sources
// tool answers with, which covers the whole store, and the counts for
// Project (the whole store when none is given).
type SourcesResult struct {
	Result  string         `json:"result"`
	Total   int            `json:"total"`
	Sources map[string]int `json:"sources"`
}

var opMemoriesSources = &ops.Op[memoryProjectIn, SourcesResult]{
	Info: ops.Info{Name: "memories.sources", Summary: "Stored facts counted by origin: user, LLM, tool.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/sources"}},
	Run: func(ctx context.Context, c ops.Caller, in memoryProjectIn) (SourcesResult, error) {
		scope, err := memoryProjectScope(c, in.Project)
		if err != nil {
			return SourcesResult{}, err
		}
		text, err := ListSources(memLLM(), scope)
		if err != nil {
			return SourcesResult{}, classifyMemory(err)
		}
		memDB, _, release, err := cachedDB(memLLM(), scope)
		if err != nil {
			return SourcesResult{}, classifyMemory(err)
		}
		defer release()
		bySource, err := memDB.Store.Stats(scope.Project)
		if err != nil {
			return SourcesResult{}, classifyMemory(err)
		}
		out := SourcesResult{Result: text, Sources: map[string]int{}}
		for src, n := range bySource {
			out.Sources[string(src)] = n
			out.Total += n
		}
		return out, nil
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
