package remotedb

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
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

// CallToolResult invokes a tool and returns its whole result, an error
// result included: for a caller relaying the result as it came.
func (r *RemoteMemoryDB) CallToolResult(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	if r == nil || r.session == nil {
		return nil, fmt.Errorf("remotedb: CallTool on closed session")
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("remotedb: %s: %w", name, err)
	}
	return result, nil
}

// CallToolStructured invokes a tool and decodes its structured result
// into dst, returning the text too. An error result is an error.
func (r *RemoteMemoryDB) CallToolStructured(ctx context.Context, name string, args map[string]any, dst any) (string, error) {
	result, err := r.CallToolResult(ctx, name, args)
	if err != nil {
		return "", err
	}
	text := extractText(result)
	if result.IsError {
		return "", fmt.Errorf("remotedb: %s returned error: %s", name, text)
	}
	if dst != nil && result.StructuredContent != nil {
		if err := decodeStructured(result.StructuredContent, dst); err != nil {
			return text, fmt.Errorf("remotedb: %s: %w", name, err)
		}
	}
	return text, nil
}

// CallToolOnce opens a session against url/token, invokes one tool,
// and closes. For one-shot admin calls outside a sync session.
func CallToolOnce(ctx context.Context, cfg Config, name string, args map[string]any) (string, error) {
	conn, err := New(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.CallTool(ctx, name, args)
}

// withAuthorStamp adds the push's device-qualified author stamp
// ("alice@laptop") to its metadata as store.AuthorStampKey. The server
// replaces caller_user with the account it signed in, so without this
// the account's other machines can't tell which machine wrote a fact.
// A stamp that names no machine (no "@", or an email's domain) and a
// stamp already present are left alone. Returns cleaned, allocated
// when nil.
func withAuthorStamp(cleaned map[string]string, callerUser string) map[string]string {
	at := strings.LastIndexByte(callerUser, '@')
	if at < 0 || at == len(callerUser)-1 || strings.Contains(callerUser[at+1:], ".") {
		return cleaned
	}
	if _, ok := cleaned[store.AuthorStampKey]; ok {
		return cleaned
	}
	if cleaned == nil {
		cleaned = map[string]string{}
	}
	cleaned[store.AuthorStampKey] = callerUser
	return cleaned
}

// withAuthorAgent adds the agent that captured a fact to its push metadata
// as types.AuthorAgentKey. The server stamps caller_agent from the key the
// push signs in with, which names one agent for every capture on the
// device; with this the remote keeps each fact's own label. A stamp already
// present is left alone. Returns cleaned, allocated when nil.
func withAuthorAgent(cleaned map[string]string, callerAgent string) map[string]string {
	if callerAgent == "" {
		return cleaned
	}
	if _, ok := cleaned[types.AuthorAgentKey]; ok {
		return cleaned
	}
	if cleaned == nil {
		cleaned = map[string]string{}
	}
	cleaned[types.AuthorAgentKey] = callerAgent
	return cleaned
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
