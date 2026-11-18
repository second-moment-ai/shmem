package mcpserver

import (
	"maps"
	"os"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/types"
)

// writeStamps returns clientMeta plus the provenance stamps an MCP write
// can truthfully record (see internal/stamps), never overwriting a key
// the client sent: a hosted-sync replay carries the stamps its capture
// recorded, and those describe the fact better than this server can.
//
// appProject is the Claude app project the agent reported. Every other
// stamp depends on where the server runs. A stdio server runs on the
// agent's machine, so its host and hosted-environment stamps are the
// agent's; when the call named no project, the project came from the
// server's own resolution, so its source is stamped too. Its own working
// directory is wherever the client launched it, so it is never used; when
// the client names the session's root (Claude Code's CLAUDE_PROJECT_DIR),
// that root's repo and current branch are stamped (see
// stamps.Workspace). An HTTP server is somewhere else entirely and stamps
// nothing of its own.
func writeStamps(clientMeta map[string]string, appProject, project string) map[string]string {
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
	// Claude Code tells its stdio MCP servers the session's root
	// directory. Repo and branch are read per call, so the branch is the
	// one checked out now.
	for k, v := range stamps.Workspace(os.Getenv("CLAUDE_PROJECT_DIR")) {
		local[k] = v
	}
	if project == "" {
		_, src := projects.ResolveProjectWithSource("")
		local[types.StampProjectSource] = string(src)
	}
	return stamps.Merge(meta, local)
}
