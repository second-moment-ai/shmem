package remotedb

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// CallTool invokes an arbitrary MCP tool on the open session and
// returns its text content. Used by sharing flows for admin-ish tools
// (create_project, share_project) that don't warrant dedicated typed
// wrappers.
func (r *RemoteMemoryDB) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	if r == nil || r.session == nil {
		return "", fmt.Errorf("remotedb: CallTool on closed session")
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", fmt.Errorf("remotedb: %s: %w", name, err)
	}
	text := extractText(result)
	if result.IsError {
		return "", fmt.Errorf("remotedb: %s returned error: %s", name, text)
	}
	return text, nil
}

// CallToolOnce opens a session against url/token, invokes one tool,
// and closes. For one-shot admin calls outside a sync session.
func CallToolOnce(ctx context.Context, url, token, name string, args map[string]any) (string, error) {
	conn, err := New(ctx, Config{URL: url, Token: token})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.CallTool(ctx, name, args)
}

// cleanClientMetadata strips keys the server derives itself before a
// push: identity comes from the bearer token (never client-asserted),
// and project/dedup_key travel as first-class params.
func cleanClientMetadata(metadata map[string]string) map[string]string {
	if len(metadata) == 0 {
		return nil
	}
	cleaned := make(map[string]string, len(metadata))
	for k, v := range metadata {
		switch k {
		case "caller_user", "caller_agent", "project", "dedup_key", "id", "via":
			continue
		}
		cleaned[k] = v
	}
	return cleaned
}
