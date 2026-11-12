package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/account"
)

// appendAccountNag ends every tool answer of a local server with
// account.NotSignedInLine while the user has a shmem account through the
// Claude app that this machine isn't signed in to: memory saved here
// isn't reaching it, and the agent is the one who can say so. It costs
// a read of remotes.json per call, plus a small cache read only when
// this machine has no server.
func appendAccountNag(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil || method != "tools/call" {
			return res, err
		}
		if r, ok := res.(*mcp.CallToolResult); ok && r != nil {
			if nag := account.NotSignedInNag(); nag != "" {
				r.Content = append(r.Content, &mcp.TextContent{Text: nag})
			}
		}
		return res, err
	}
}
