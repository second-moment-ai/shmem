package mcpserver

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
)

// addMemoryTools registers the core memory surface: the tools that read,
// write, and describe facts. These are the tools every shmem client uses,
// and three of them — add_memory, list_facts_since, delete_memory — also
// carry hosted sync, which is built on the MCP tool surface rather than a
// separate protocol. They are the strictest compatibility case in the server.
func addMemoryTools(server *mcp.Server, l llm.LLM, version string, hosted bool) {
	// add_memory's lead sentence is hosted-aware: a local stdio server's
	// session is captured by hooks, so add_memory is for explicit one-off
	// "remember this" writes; a hosted server has no hook, so it must not
	// claim automatic capture (that would tell the agent nothing needs
	// saving) — instead session capture points at session_digest and
	// add_memory stays for single explicit facts.
	addMemoryAtomicSuffix := "\n\nFacts are atomic: store one self-contained statement per call, with the names and keywords it should be found by. Retrieval is keyword-based, so an entity buried mid-paragraph in a multi-fact blob becomes unfindable. Never concatenate several facts into one write — split them into separate calls, or use add_memory_batch.\n\nArgs:\n    content: One atomic fact — a single self-contained statement\n    source: Origin — one of \"user\", \"llm\", \"tool\" (default: \"user\")\n    app_project: The Claude app project this conversation belongs to, if you are working inside one (omit otherwise)"
	addMemoryDesc := "Use to preserve information across sessions — decisions, preferences, important context. Usually saved automatically by hooks; call directly only when the user explicitly asks to remember something." + addMemoryAtomicSuffix
	if hosted {
		addMemoryDesc = "Use to preserve a single fact across sessions — a decision, preference, or piece of context — when the user explicitly asks to remember something. This session has no automatic hook capture; to record decisions and deliverables as they settle, use session_digest rather than many add_memory calls." + addMemoryAtomicSuffix
	}

	// recall_memory
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "recall_memory",
			Annotations: annReadOnly,
			Description: "Use when you need raw facts from past conversations — e.g., scanning recent entries, finding specific decisions, or building context for a task. Returns timestamped facts ranked by relevance.\n\nArgs:\n    query: Natural language search query\n    max_facts: Maximum facts to return (default: all matching)\n    token_budget: Maximum tokens to return; uses greedy packing to maximize relevance per token (default: 8000)\n    max_fact_tokens: Maximum tokens per individual fact before truncation (default: 500). Increase if you need full content of long entries.\n    caller_user: Filter results to facts stored by this user (e.g. \"alice@macbook\")\n    caller_agent: Filter results to facts stored by this agent (e.g. \"claude-code\")\n    metadata: Only include facts whose metadata matches, e.g. {\"branch\": \"dev\"} or {\"thread\": [\"t1\", \"t2\"]}",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input RecallInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			meta, err := ParseMetaFilter(input.Metadata)
			if err != nil {
				return nil, nil, err
			}
			scope.Meta = meta
			scope.Reader = callerFromRequest(request)
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			syncBeforeRead(scope)
			result, err := RecallMemory(l, scope, input.Query, input.MaxFacts, input.TokenBudget, input.MaxFactTokens, input.Since, input.Before, input.CallerUser, input.CallerAgent)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result + draftNotice(scope, true)}},
			}, nil, nil
		},
	)

	// add_memory
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "add_memory",
			Annotations: annAdditive,
			Description: addMemoryDesc,
		},
		func(_ context.Context, request *mcp.CallToolRequest, input AddInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return nil, nil, err
			}
			meta := writeStamps(clientOf(request), input.Metadata, input.AppProject, input.Project)
			source := input.Source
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
			identity := callerFromRequest(request)
			// Parse optional timestamp; bad format silently falls
			// back to server-now rather than rejecting the write —
			// pending-queue replay should never fail on a timestamp
			// quirk.
			var ts time.Time
			if input.Timestamp != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, input.Timestamp); err == nil {
					ts = parsed
				}
			}
			result, err := AddMemoryFull(l, scope, input.Content, source, identity, meta, input.ID, input.DedupKey, ts)
			if err != nil {
				return nil, nil, err
			}
			// Hookless harnesses get the scan pipeline through the MCP
			// surface: the server's sweep after writes, and a notice when
			// it has produced something.
			noteWrite(scope)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result + draftNotice(scope, false)}},
			}, nil, nil
		},
	)

	// delete_memory
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "delete_memory",
			Annotations: annDestructive,
			Description: "Use when the user asks to forget something or correct stored information. Find fact IDs with recall_memory first. A fact in a shared space is retracted from every space the user can write to before it is deleted; one still held by a space the user can only read is kept, and the result says so.\n\nArgs:\n    fact_ids: List of fact IDs to delete",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input DeleteInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return nil, nil, err
			}
			var result string
			var err error
			if scope.User == "" {
				result, err = deleteLocal(scope, input.FactIDs, callerFromRequest(request).Agent)
			} else {
				// Authenticated callers delete server-side; DeleteMemory
				// retracts from the shared projects the caller can write.
				result, err = DeleteMemory(l, scope, input.FactIDs)
			}
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	// ask_memory
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "ask_memory",
			Annotations: annReadOnly,
			Description: "Use when the user asks about past work, decisions, or conversations. Retrieves relevant facts and generates a grounded answer. Preferred over recall_memory for most questions. The answer cites the facts it relies on with [n] markers, listed under Sources with their fact ids; share_show previews one by id.\n\nArgs:\n    question: Natural language question about past conversations or stored information\n    caller_user: Filter context to facts stored by this user (e.g. \"alice@macbook\")\n    caller_agent: Filter context to facts stored by this agent (e.g. \"claude-code\")\n    metadata: Only draw the answer from facts whose metadata matches, e.g. {\"branch\": \"dev\"}",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input AskInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			meta, err := ParseMetaFilter(input.Metadata)
			if err != nil {
				return nil, nil, err
			}
			scope.Meta = meta
			scope.Reader = callerFromRequest(request)
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			syncBeforeRead(scope)
			result, out, err := askMemory(l, scope, input.Question, input.Now, input.CallerUser, input.CallerAgent)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: result + draftNotice(scope, true)}},
				StructuredContent: out,
			}, nil, nil
		},
	)

	// get_stats
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "get_stats",
			Annotations: annReadOnly,
			Description: "Use to check memory usage — fact count, index sizes, storage details. Helpful for diagnostics or when the user asks about their memory.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Project string `json:"project,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			result, err := GetStats(l, scope)
			if err != nil {
				return nil, nil, err
			}
			result += updateNotice(version)
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	// add_memory_batch — bulk-write tool used by hosted-mode bulk
	// migration (and any future bulk path). One flock + LoadDB +
	// Save covers the whole batch, vs. the per-call cost on the
	// single-add path. See AddMemoryBatch. Issue #113.
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "add_memory_batch",
			Annotations: annAdditive,
			Description: "Internal bulk-write endpoint. Inserts an array of facts under one transaction; structured response counts stored / deduped / skipped / failed. Each entry must be one atomic fact (a single self-contained statement) — do not pack multiple facts into one entry. Not for agent use — use add_memory for one-off writes.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input BatchAddInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return nil, nil, err
			}
			client := clientOf(request)
			for i := range input.Facts {
				input.Facts[i].Metadata = writeStamps(client, input.Facts[i].Metadata, "", input.Facts[i].Project)
			}
			out, err := AddMemoryBatch(l, scope, input.Facts, callerFromRequest(request))
			if err != nil {
				return nil, nil, err
			}
			if out.Stored > 0 {
				noteWrite(scope)
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
					"Batch: stored=%d deduped=%d skipped=%d failed=%d",
					out.Stored, out.Deduped, out.Skipped, out.Failed)}},
			}, nil, nil
		},
	)

	// list_facts_since — hosted-mode sync pull endpoint. Not for
	// agent use; structured response is shaped for client-code
	// consumption (see ListFactsSinceOutput). Issue #113.
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "list_facts_since",
			Annotations: annReadOnly,
			Description: "Feed endpoint for client code: returns facts written after a given timestamp, oldest first, paged by limit and next_since. Hosted-mode shmem clients pull other-machine writes with it. Optional project and metadata filters (same metadata shape as recall_memory) narrow the feed. Agents answering a question should use ask_memory / recall_memory instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input ListFactsSinceInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			meta, err := ParseMetaFilter(input.Metadata)
			if err != nil {
				return nil, nil, err
			}
			scope.Meta = meta
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			syncBeforeRead(scope)
			out, err := ListFactsSince(l, scope, input.Since, input.AfterSeq, input.Limit)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				// Also include a human-readable summary so a
				// confused agent that calls this tool gets a
				// recognizable answer rather than empty text.
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Returned %d facts since %s (has_more=%v).", len(out.Facts), input.Since, out.HasMore)}},
			}, nil, nil
		},
	)

	// list_sources
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "list_sources",
			Annotations: annReadOnly,
			Description: "Use to see the breakdown of stored memories by origin (user messages, LLM responses, tool outputs).",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Project string `json:"project,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			result, err := ListSources(l, scope)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)
}
