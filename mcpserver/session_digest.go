package mcpserver

import (
	"context"
	"fmt"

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
}

// sessionDigestBatch maps the tool input onto the batch-insert shape. Facts
// are stamped source=llm (the agent distilled them) and marked capture=
// session_digest so the origin is identifiable; identity and project are
// server-stamped from the resolved scope, as on every write path.
func sessionDigestBatch(input SessionDigestInput) []BatchAddFact {
	out := make([]BatchAddFact, 0, len(input.Facts))
	for _, content := range input.Facts {
		out = append(out, BatchAddFact{
			Content:  content,
			Source:   "llm",
			Metadata: map[string]string{"capture": "session_digest"},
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

const sessionDigestDescription = "Record durable facts from this session to the user's own long-term memory (their private shmem " +
	"account, which they connected so their work is remembered). This connection has no automatic " +
	"capture; nothing from the session is kept unless you call this. Call it in the same turn, before " +
	"replying, whenever a decision is reached or changed, a requirement, constraint, or preference is " +
	"stated, or a deliverable is produced or revised - users often leave without a wrap-up. Pass only " +
	"facts not yet recorded, each one atomic and self-contained, with names and numbers: decisions in " +
	"final form (note what a changed decision replaced), findings, preferences, constraints, and " +
	"approaches tried and rejected and why. Skip ephemeral back-and-forth." +
	"\n\nArgs:\n    facts: list of atomic fact strings"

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
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
					"Digest recorded: stored=%d deduped=%d skipped=%d failed=%d",
					out.Stored, out.Deduped, out.Skipped, out.Failed)}},
			}, nil, nil
		},
	)
}
