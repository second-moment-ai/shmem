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
// there is no per-call project override, since the tool fires autonomously at
// milestones, not in response to a user naming a target.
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

const sessionDigestDescription = "Record the durable takeaways from this session to long-term memory. " +
	"Call at a natural milestone — after a decision is reached, a task is defined or completed, or the session " +
	"winds down — not every turn. Pass a list of atomic, self-contained facts a teammate resuming this work later " +
	"would want: decisions in their final form (if a choice changed during the session, store the one you ended on, " +
	"not the earlier value as though it still holds), requirements, findings, preferences, and environment constraints. " +
	"Also record approaches that were tried and rejected and why — a dead end has real value later because it stops the " +
	"next session repeating it. Skip the ephemeral back-and-forth.\n\nArgs:\n    facts: list of atomic fact strings"

// registerSessionDigest wires the session_digest tool. Called from NewServer
// only when the server is hosted (non-stdio transport).
func registerSessionDigest(server *mcp.Server, l llm.LLM) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "session_digest",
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
				sweeps.markDirty(scope)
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
