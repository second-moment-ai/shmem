package cli

import (
	"context"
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
		return "", fmt.Errorf("no default remote configured; run `shmem remote add origin <url> --token <token>` first")
	}
	return callToolOn(ctx, r, toolName, args)
}

// callToolOn calls a tool on r, which need not be saved in remotes.json:
// login checks a new credential with it before saving the credential.
func callToolOn(ctx context.Context, r remotes.Remote, toolName string, args map[string]any) (string, error) {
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
		return "", fmt.Errorf("connect to %s: %w", r.URL, err)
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
		return "", fmt.Errorf("%s: %w", toolName, err)
	}
	text := contentToString(result.Content)
	if result.IsError {
		return text, fmt.Errorf("%s: %s", toolName, text)
	}
	return text, nil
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
