package mcpserver

import (
	"maps"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/types"
)

// mcpClient is what a tool call tells a stdio server about the agent
// that made it: the client's name from the MCP handshake, and the call's
// _meta.
type mcpClient struct {
	name string
	meta map[string]any
}

// Client names agents report in the MCP handshake, as observed.
const (
	clientClaudeCode = "claude-code"
	clientCodex      = "codex-mcp-client"
	clientGemini     = "gemini-cli-mcp-client"
)

func clientOf(req *mcp.CallToolRequest) mcpClient {
	c := mcpClient{name: clientName(req)}
	if req != nil && req.Params != nil {
		c.meta = req.Params.GetMeta()
	}
	return c
}

// workspaceRoot is the agent session's root directory, for the clients
// known to tell a stdio server what it is, or "".
//
//   - Claude Code passes it as CLAUDE_PROJECT_DIR.
//   - Codex and Gemini CLI start their stdio servers in the session's
//     working directory (Codex's -C, Gemini's launch directory) and pass
//     no variable, so the server's own cwd is the root.
//
// It is keyed on the client's name: environment variables leak into
// nested agents (a Gemini CLI started from inside a Claude Code session
// passes CLAUDE_PROJECT_DIR through), and an unknown client's cwd says
// nothing about where its agent works.
func (c mcpClient) workspaceRoot() string {
	switch c.name {
	case clientClaudeCode:
		return os.Getenv("CLAUDE_PROJECT_DIR")
	case clientCodex, clientGemini:
		if wd, err := os.Getwd(); err == nil {
			return wd
		}
	}
	return ""
}

// sessionID is the agent's id for the conversation behind the call, or "".
// Claude Code passes it to stdio servers as CLAUDE_CODE_SESSION_ID (the id
// at spawn time; it does not follow /clear). Codex sends it with every
// tool call in _meta.
func (c mcpClient) sessionID() string {
	switch c.name {
	case clientClaudeCode:
		return os.Getenv("CLAUDE_CODE_SESSION_ID")
	case clientCodex:
		if turn, ok := c.meta["x-codex-turn-metadata"].(map[string]any); ok {
			if id, _ := turn["session_id"].(string); id != "" {
				return id
			}
		}
		if id, _ := c.meta["sessionId"].(string); id != "" {
			return id
		}
	}
	return ""
}

// writeStamps returns clientMeta plus the provenance stamps an MCP write
// can truthfully record (see internal/stamps), never overwriting a key
// the client sent: a hosted-sync replay carries the stamps its capture
// recorded, and those describe the fact better than this server can.
//
// appProject is the Claude app project the agent reported. Every other
// stamp depends on where the server runs. A stdio server runs on the
// agent's machine, so its host and hosted-environment stamps are the
// agent's; when the call named no project, the project came from the
// server's own resolution, so its source is stamped too. For a client
// that says where its session is rooted (see workspaceRoot), that root's
// repo and current branch are stamped (see stamps.Workspace), and its
// session id when it gives one. An HTTP server is somewhere else entirely
// and stamps nothing of its own.
func writeStamps(client mcpClient, clientMeta map[string]string, appProject, project string) map[string]string {
	var meta map[string]string
	if len(clientMeta) > 0 {
		meta = maps.Clone(clientMeta)
	}
	if ap := strings.TrimSpace(appProject); ap != "" {
		if meta == nil {
			meta = map[string]string{}
		}
		if _, ok := meta[types.StampAppProject]; !ok {
			meta[types.StampAppProject] = ap
		}
	}
	if !stdioTransport.Load() {
		return meta
	}
	local := stamps.Process()
	// Repo and branch are read per call, so the branch is the one checked
	// out now.
	for k, v := range stamps.Workspace(client.workspaceRoot()) {
		local[k] = v
	}
	if id := client.sessionID(); id != "" {
		local["session_id"] = id
	}
	if project == "" {
		_, src := projects.ResolveProjectWithSource("")
		local[types.StampProjectSource] = string(src)
	}
	return stamps.Merge(meta, local)
}
