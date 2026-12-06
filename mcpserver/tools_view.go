package mcpserver

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/view"
)

// ReadViewInput is read_view's input.
type ReadViewInput struct {
	Query   string `json:"query" jsonschema:"the task or question to find view rows for"`
	Project string `json:"project,omitempty" jsonschema:"limit to one project's rows"`
	Limit   int    `json:"limit,omitempty" jsonschema:"rows to return (default 5)"`
}

// readViewMaxBytes bounds read_view's reply, which cuts the least
// decisive content first.
const readViewMaxBytes = 24000

// registerReadView adds read_view, the view index's read surface. It is
// registered only when the view is enabled (SHMEM_VIEW), on a local
// server.
func registerReadView(server *mcp.Server, l llm.LLM) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "read_view",
			Annotations: annReadOnly,
			Description: "Use at the start of a task, before recall_memory: returns the memory view's rows relevant to a task description — a merged summary per project, person, task family or rule scope, plus the user's rules, preferences and decisions quoted verbatim. Follow the verbatim exceptions over the summary. Fall back to recall_memory or ask_memory for anything the rows don't cover.\n\nArgs:\n    query: The task or question\n    project: Limit to one project's rows (default: all)\n    limit: Rows to return (default 5)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input ReadViewInput) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.CrossUser {
				return nil, nil, errors.New("read_view reads this machine's own store only")
			}
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			memDB, _, release, err := cachedDB(l, scope)
			if err != nil {
				return nil, nil, err
			}
			defer release()
			res, err := view.Read(memDB.Store, input.Query, view.ReadOptions{Project: input.Project, Limit: input.Limit})
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: view.Format(res, view.FormatOptions{MaxBytes: readViewMaxBytes})}},
			}, nil, nil
		},
	)
}
