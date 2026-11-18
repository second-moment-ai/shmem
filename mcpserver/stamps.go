package mcpserver

import (
	"maps"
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
// server's own resolution, so its source is stamped too. Its working
// directory is wherever the client launched it, not where the agent is
// working, so repo, branch and dir are left off. An HTTP server is
// somewhere else entirely and stamps nothing of its own.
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
	if project == "" {
		_, src := projects.ResolveProjectWithSource("")
		local[types.StampProjectSource] = string(src)
	}
	return stamps.Merge(meta, local)
}
