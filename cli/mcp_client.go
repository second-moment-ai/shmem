package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// callRemoteTool connects to the default remote shmem server over MCP
// streamable-http, calls the named tool, and returns its textual result.
//
// This is the routing target for hosted-aware admin commands. When
// hostedEnabled() is true, group/project management commands call this
// helper so the operation hits the server's groups.json — not the
// client's local copy, which the server doesn't consult.
//
// Auth is the bearer token from ~/.shmem/remotes.json. The MCP SDK's
// StreamableClientTransport doesn't expose a per-request hook for
// headers, so we attach Authorization at the http.RoundTripper layer
// via bearerTransport.
//
// One MCP session is opened per call (initialize + tools/call + close).
// That's two round trips for a single command, which is fine for
// interactive CLI ops; batching is a future optimization if anyone runs
// these in a loop.
func callRemoteTool(ctx context.Context, toolName string, args map[string]any) (string, error) {
	store, err := remotes.Load()
	if err != nil {
		return "", fmt.Errorf("load remotes: %w", err)
	}
	r, ok := store.DefaultRemote()
	if !ok {
		return "", fmt.Errorf("this machine isn't signed in to a shmem server. To sign in: shmem login")
	}
	return callToolOn(ctx, r, toolName, args)
}

// callToolOn calls a tool on r, which need not be saved in remotes.json:
// login checks a new credential with it before saving the credential.
func callToolOn(ctx context.Context, r remotes.Remote, toolName string, args map[string]any) (string, error) {
	text, _, err := callToolResultOn(ctx, r, toolName, args)
	return text, err
}

// callRemoteToolStructured calls a tool on the default remote and
// decodes its structured result into out. It returns the result's text
// as well; a tool that returns no structured result leaves out as it
// was and reports ok false.
func callRemoteToolStructured(ctx context.Context, toolName string, args map[string]any, out any) (text string, ok bool, err error) {
	store, err := remotes.Load()
	if err != nil {
		return "", false, fmt.Errorf("load remotes: %w", err)
	}
	r, found := store.DefaultRemote()
	if !found {
		return "", false, fmt.Errorf("this machine isn't signed in to a shmem server. To sign in: shmem login")
	}
	text, result, err := callToolResultOn(ctx, r, toolName, args)
	if err != nil || result == nil || result.StructuredContent == nil {
		return text, false, err
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		return text, false, fmt.Errorf("%s: %w", toolName, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return text, false, fmt.Errorf("%s: read its answer: %w", toolName, err)
	}
	return text, true, nil
}

// callToolResultOn is callToolOn with the whole result as well.
func callToolResultOn(ctx context.Context, r remotes.Remote, toolName string, args map[string]any) (string, *mcp.CallToolResult, error) {
	transport := &mcp.StreamableClientTransport{
		Endpoint: r.URL,
		HTTPClient: &http.Client{
			Transport: &bearerTransport{bearer: r.Bearer(), base: http.DefaultTransport},
			Timeout:   30 * time.Second,
		},
		// We're a one-shot CLI caller (initialize → tools/call → close); we
		// don't need server-pushed notifications, and behind CloudFront the
		// standalone SSE GET buffers/stalls indefinitely. Per the spec this
		// stream is optional, so we skip it.
		DisableStandaloneSSE: true,
	}

	client := mcp.NewClient(&mcp.Implementation{
		Name:    "shmem-cli",
		Version: "v0.2",
	}, nil)

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return "", nil, fmt.Errorf("connect to %s: %w", r.URL, err)
	}
	defer session.Close()

	if args == nil {
		args = map[string]any{}
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", toolName, err)
	}
	text := contentToString(result.Content)
	if result.IsError {
		return text, result, fmt.Errorf("%s: %s", toolName, text)
	}
	return text, result, nil
}

// bearerTransport wraps an http.RoundTripper to add an Authorization
// header. We clone the request to avoid mutating the caller's copy —
// the SDK reuses request objects across retries.
type bearerTransport struct {
	bearer func(context.Context) (string, error)
	base   http.RoundTripper
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := b.bearer(req.Context())
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return b.base.RoundTrip(r)
}

// contentToString flattens an MCP tool result's content slice into a
// single string. Server tools in this codebase return one TextContent
// per call, but the slice is the protocol shape so we tolerate
// multi-element results by newline-joining them.
func contentToString(content []mcp.Content) string {
	var sb strings.Builder
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}
