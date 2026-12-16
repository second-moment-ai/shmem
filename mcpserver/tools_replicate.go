package mcpserver

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Replication's write path. A fact already stored on one machine reaches
// its account's server, and from there the account's other machines,
// with its metadata as stored, including the keys shmem keeps for
// itself under types.ReservedMetaPrefix (the read label, among others).
// Agents write through add_memory and add_memory_batch, which refuse
// those keys; sync writes through the two tools here, which carry them.
// Clients reach them through remotedb (a queued push, the first upload
// at sign-in, shmem push --all).
//
// They are registered on a hosted (HTTP) server only, as session_digest
// is, since sync never reaches a local stdio server; so they are not in
// toolOperations or mcpOnlyTools, which TestOperationParity checks
// against the stdio server's tools. On a hosted server any caller whose
// token may write can call them, as it can add_memory_batch.
//
// Replication copies a caller's own facts into its own root. A write
// into another account's project (scope.CrossUser) keeps only metadata
// that may cross accounts (store.TravelsEntry), as every write there
// does: of shmem's own keys, only a share event's kind, so a writer in
// another account can never set a read label or other shmem_ key in the
// owner's root.

const (
	replicateTool      = "replicate_memory"
	replicateBatchTool = "replicate_memory_batch"
)

// legacySyncPush reports whether an add_memory or add_memory_batch write
// is a sync push from a client that predates the replication tools
// (v0.3.52 and earlier): it carries a dedup_key and comes from a session
// that names itself as remotedb's default client, as those clients'
// sync sessions do, on a hosted server (sync never reaches a stdio one). Such a write keeps the old exemption from the
// reserved-key check, so an older client still pushes a fact that a
// newer binary on the same store labelled (a read, say) instead of
// leaving it queued for good. An agent's harness names itself, so an
// agent's write is refused even with a dedup_key.
//
// Known limit: a client that sends this name and a dedup_key can still
// write shmem_ keys through the agent-facing tools. The exemption can
// go in the release after the first one with the replication tools,
// once clients from before them are no longer supported.
func legacySyncPush(request *mcp.CallToolRequest, dedupKey string) bool {
	return !stdioTransport.Load() && dedupKey != "" && clientName(request) == remotedb.DefaultClientName
}

// addReplicateTools registers the replication tools.
func addReplicateTools(server *mcp.Server, l llm.LLM) {
	// replicate_memory: one fact, as add_memory takes it (sync's queue
	// drain pushes one fact per call).
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        replicateTool,
			Annotations: annAdditive,
			Description: "Sync endpoint for shmem clients: stores one fact that a machine of this account already stores, keeping its id, timestamp, dedup_key and metadata. Not for agent use; use add_memory to remember something.",
		},
		func(ctx context.Context, request *mcp.CallToolRequest, input AddInput) (*mcp.CallToolResult, any, error) {
			ctx, call := withMCPCall(ctx, request)
			call.replicated = true
			res, err := opMemoriesAdd.Run(ctx, callerOf(request), input)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: res.Result}},
			}, nil, nil
		},
	)

	// replicate_memory_batch: many facts, as add_memory_batch takes them
	// (a first upload, shmem push --all).
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        replicateBatchTool,
			Annotations: annAdditive,
			Description: "Sync endpoint for shmem clients: stores facts that a machine of this account already stores, under one transaction, keeping their ids, timestamps, dedup_keys and metadata. Not for agent use; use add_memory to remember something.",
		},
		batchAdd(l, func(*mcp.CallToolRequest, BatchAddFact) bool { return true }),
	)
}

// batchAdd is the handler add_memory_batch and replicate_memory_batch
// share. replicated reports whether an entry replicates a stored fact,
// whose shmem_ keys it carries; any other entry that sets one refuses
// the whole call, before anything is written.
func batchAdd(l llm.LLM, replicated func(*mcp.CallToolRequest, BatchAddFact) bool) mcp.ToolHandlerFor[BatchAddInput, any] {
	return func(_ context.Context, request *mcp.CallToolRequest, input BatchAddInput) (*mcp.CallToolResult, any, error) {
		scope := scopeFromRequest(request)
		if err := checkPermission(&scope, permissions.PermWrite); err != nil {
			return nil, nil, err
		}
		// Keys under shmem_ are shmem's own (see types.ReservedMetaPrefix),
		// as on add_memory.
		for i, f := range input.Facts {
			if !replicated(request, f) {
				if err := types.CheckClientMetaKeys(f.Metadata); err != nil {
					return nil, nil, fmt.Errorf("facts[%d]: %w", i, err)
				}
			}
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
	}
}
