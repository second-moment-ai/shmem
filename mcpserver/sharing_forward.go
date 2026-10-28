package mcpserver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// Sharing needs a server: it is how what one shares reaches anyone else.
// So the sharing workspace lives on the server, in the account's root,
// and a local shmem-mcp (an agent host's STDIO server) relays its
// sharing tools to the user's remote, which runs them. With no remote,
// they say sharing needs one.

// forwardBudget bounds one relayed sharing call, including the push of
// queued writes that precedes it.
const forwardBudget = 2 * time.Minute

// addSharingTool registers a sharing tool: an authenticated caller's call
// runs here, on their account's workspace; a local caller's is relayed
// to the remote (see forwardSharing).
func addSharingTool[In any](server *mcp.Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	mcp.AddTool(server, t, func(ctx context.Context, request *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		if res, forwarded, err := forwardSharing(ctx, request); forwarded {
			return res, nil, err
		}
		return h(ctx, request, input)
	})
}

// forwardRemote is the remote a local caller's sharing calls go to;
// swapped in tests.
var forwardRemote = func() (remotes.Remote, bool) {
	store, err := remotes.Load()
	if err != nil {
		return remotes.Remote{}, false
	}
	return store.DefaultRemote()
}

// forwardSharing relays a local caller's sharing call to the remote with
// the caller's arguments, after pushing writes still queued here (a fact
// to share must reach the server first). forwarded is false for an
// authenticated caller, whose call runs on this server.
func forwardSharing(ctx context.Context, request *mcp.CallToolRequest) (_ *mcp.CallToolResult, forwarded bool, _ error) {
	if scopeFromRequest(request).User != "" {
		return nil, false, nil
	}
	r, ok := forwardRemote()
	if !ok {
		return nil, true, staging.ErrNoServer
	}
	ctx, cancel := context.WithTimeout(ctx, forwardBudget)
	defer cancel()
	withLocalSync(func(s *sync.SyncedMemoryDB) { _, _ = s.FlushPending(ctx) })

	var args any
	if request.Params != nil && len(request.Params.Arguments) > 0 {
		args = json.RawMessage(request.Params.Arguments)
	}
	conn, err := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer(), ClientName: callerFromRequest(request).Agent})
	if err != nil {
		return nil, true, err
	}
	defer conn.Close()
	res, err := conn.CallToolResult(ctx, request.Params.Name, args)
	return res, true, err
}
