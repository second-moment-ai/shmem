package mcpserver

import (
	"context"
	"net/http"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/ops"
)

// LocalAPI serves the named operations over HTTP for this machine's own
// store: routes by pattern, as apiRoutes returns them, for a program on
// this machine (the dashboard) to mount on its own server. The caller is
// the machine's user (no account, as for a stdio MCP server), labelled
// agent; surface names the usage-log surface its reads are recorded
// under. The operations run with l. Nothing here authenticates a request
// or answers CORS: the program mounting the routes decides who may
// reach them. A name that isn't an operation panics.
func LocalAPI(l llm.LLM, agent, surface string, names ...string) map[string]http.Handler {
	memoryLLM.Store(&l)
	byName := map[string]ops.Handler{}
	for _, op := range operations.All() {
		byName[op.Describe().Name] = op
	}
	c := ops.Caller{Agent: agent}
	routes := map[string]http.Handler{}
	for _, name := range names {
		op, ok := byName[name]
		if !ok {
			panic("mcpserver: LocalAPI: no operation named " + name)
		}
		routes[op.Describe().HTTP.Pattern()] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), mcpCallKey{}, &mcpCall{surface: surface})
			out, err := op.Serve(ctx, c, func(in any) error { return decodeInput(r, in) })
			if err != nil {
				writeOpError(w, classify(err))
				return
			}
			writeOpResult(w, out)
		})
	}
	routes["/v1/"] = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeOpError(w, ops.Errorf(ops.NotFound, "no such API route"))
	})
	return routes
}

// LocalDBCache is the process's cache of this machine's own store, the
// one operations served by LocalAPI read, so a program that serves them
// and also reads the store itself keeps one index in memory, not two.
func LocalDBCache(l llm.LLM) (*db.Cache, error) {
	path, err := GetDBPathScoped(RequestScope{})
	if err != nil {
		return nil, err
	}
	return globalCacheRegistry.get(path, l)
}
