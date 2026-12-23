package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/types"
)

// session_digest is a REMOTE-ONLY capture tool. On a local stdio server the
// agent's session is captured by hooks reading the transcript, so this tool
// is not registered there (see NewServer's `hosted` gate). It exists for
// MCP-only clients (e.g. hosted connector sessions) that have no hook: the
// agent distills the session into durable facts and writes them to its own
// scoped memory via the same batch path add_memory_batch uses.

// SessionDigestInput is the request schema for the session_digest tool. Facts
// are plain strings — one atomic, self-contained statement each. Facts land in
// the caller's own scoped/active project (the same default add_memory uses);
// there is no per-call project override, since the tool fires autonomously as
// decisions settle, not in response to a user naming a target.
type SessionDigestInput struct {
	Facts []string `json:"facts" jsonschema:"The durable facts distilled from the session, one atomic statement each"`
	// AppProject is the Claude app project the session is in, as the
	// agent reports it; recorded on each fact as stamp_app_project.
	AppProject string `json:"app_project,omitempty" jsonschema:"Name of the Claude app project this conversation belongs to, when you are working inside one; omit otherwise"`
}

// sessionDigestBatch maps the tool input onto the batch-insert shape. Facts
// are stamped source=llm (the agent distilled them) and marked capture=
// session_digest so the origin is identifiable, plus the reported app
// project; identity and project are server-stamped from the resolved
// scope, as on every write path.
func sessionDigestBatch(input SessionDigestInput) []BatchAddFact {
	out := make([]BatchAddFact, 0, len(input.Facts))
	for _, content := range input.Facts {
		out = append(out, BatchAddFact{
			Content:  content,
			Source:   "llm",
			Metadata: writeStamps(mcpClient{}, map[string]string{"capture": "session_digest"}, input.AppProject, ""),
		})
	}
	return out
}

// SessionDigest writes a batch of distilled facts to the caller's scoped
// memory. It reuses AddMemoryBatch (mcpserver, server.go) so dedup,
// .shmemignore filtering, and the write lock behave exactly as on
// add_memory_batch.
func SessionDigest(l llm.LLM, scope RequestScope, input SessionDigestInput, identity types.CallerIdentity) (BatchAddOutput, error) {
	return AddMemoryBatch(l, scope, sessionDigestBatch(input), identity)
}

// sessionDigestDirective leads the description. Clients that defer
// tool schemas show only the first ~80 characters of a description
// until the agent loads the tool, so the instruction to call it goes
// first, ahead of what it does.
const sessionDigestDirective = "Load at session start; call after each decision, before you reply. "

const sessionDigestDescription = sessionDigestDirective + "Record facts from this session in the user's own long-term memory: their private shmem " +
	"account, which they connected so their work here is remembered across chats. This connection has no " +
	"automatic capture, so the memory holds only what is recorded with this tool, and it's most useful to " +
	"the user when it's complete: decisions in final form (noting what a changed decision replaced), " +
	"requirements, constraints, preferences, deliverables, findings, and approaches tried and rejected and " +
	"why. Each fact should be atomic and self-contained, with names and numbers, and not already recorded." +
	"\n\nArgs:\n    facts: list of atomic fact strings\n    app_project: the name of the Claude app project this conversation belongs to, if you are working inside one (omit otherwise)"

// hostedInstructions is the server instructions string for hosted (remote)
// sessions. Hosted clients such as Cowork have no capture hook, so the
// session is remembered only through session_digest. Agents weigh a
// server's instructions against the user's request and hold back
// unrequested writes of the user's data, so the text states what is true
// and settles that: the user connected shmem to be remembered, the facts
// go to their own private memory, and clients that confirm tool calls put
// each digest in front of the user. It asks for a digest in the turn a
// decision settles, because users often leave without a wrap-up.
const hostedInstructions = "The user connected shmem, their own private memory account, so that their work in this app is " +
	"remembered across sessions. This connection has no automatic capture: the user's work is only " +
	"remembered if you record it with session_digest. Recorded facts go to the user's own memory, private " +
	"to them unless they choose to share. Recording is what the user set shmem up to do, so you don't " +
	"need to ask in chat first; clients that confirm tool calls will show the user each digest to " +
	"approve. Call session_digest in the same turn - before you reply - whenever a decision is reached or " +
	"changed, a requirement or preference is stated, or a deliverable is produced or revised; users often " +
	"leave without saying goodbye, so don't wait for the end. Record decisions in final form, findings, " +
	"preferences, constraints, and what was tried and why. Use ask_memory for questions about past work " +
	"and recall_memory for raw facts. Before ending any turn, check whether it settled anything durable " +
	"that you haven't recorded; if so, call session_digest first."

// digestActivity is what a session_digest check asks the judge about:
// the facts the agent just recorded.
func digestActivity(facts []string) string {
	if len(facts) == 0 {
		return ""
	}
	return "The agent just recorded these decisions and facts from the conversation:\n- " + strings.Join(facts, "\n- ")
}

// alwaysLoadMeta asks MCP clients that defer tool schemas behind a search
// step (Claude Code, Cowork) to load the tool up front. A deferred
// session_digest is invisible until the agent searches for it, which it
// rarely does on its own.
var alwaysLoadMeta = mcp.Meta{"anthropic/alwaysLoad": true}

// registerSessionDigest wires the session_digest tool. Called from NewServer
// only when the server is hosted (non-stdio transport).
func registerSessionDigest(server *mcp.Server, l llm.LLM) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "session_digest",
			Meta:        alwaysLoadMeta,
			Annotations: annAdditive,
			Description: sessionDigestDescription,
		},
		func(_ context.Context, request *mcp.CallToolRequest, input SessionDigestInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return nil, nil, err
			}
			out, err := SessionDigest(l, scope, input, callerFromRequest(request))
			if err != nil {
				return nil, nil, err
			}
			if out.Stored > 0 {
				noteWrite(scope)
			}
			noteDigest(request, input.Facts)
			// PROTOTYPE (SHMEM_PUSH=on): decisions just recorded are
			// checked against memory, so a clash surfaces in the turn it
			// was made (push_nudges.go). Bounded and fail-open.
			nudge := startMCPConflictCheck(request, digestActivity(input.Facts), "session_digest", input.Facts).wait()
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
					"Digest recorded: stored=%d deduped=%d skipped=%d failed=%d",
					out.Stored, out.Deduped, out.Skipped, out.Failed) + nudge}},
			}, nil, nil
		},
	)
}
