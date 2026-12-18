// Command shmem-mcp runs the shmem MCP server.
//
// Usage:
//
//	shmem-mcp                                          # STDIO transport (default)
//	shmem-mcp --transport streamable-http              # HTTP transport
//	shmem-mcp --transport sse --port 9000              # SSE on custom port
//	shmem-mcp keys create <user>                       # issue an API key (also list, rotate, revoke, migrate)
//	shmem-mcp accounts                                 # list accounts and how each signs in
//
// HTTP auth: per-key bearer tokens from <SHMEM_ROOT>/keys.json (stored
// as SHA-256 hashes; see `shmem-mcp keys`) when it exists, and per-user OIDC login when SHMEM_OAUTH_ISSUER is set.
//
// Environment variables:
//
//	SHMEM_PROJECT        — Project name (default: "default")
//	SHMEM_ROOT           — Root directory (default: ~/.shmem)
//	SHMEM_DB_PATH        — Explicit DB path (advanced, overrides project system)
//	SHMEM_LLM_PROVIDER   — ollama/anthropic/mock (default: ollama)
//	SHMEM_LLM_MODEL      — Model name
//	SHMEM_OLLAMA_URL     — Ollama server URL
//	ANTHROPIC_API_KEY    — For anthropic provider
//	SHMEM_CALLER_USER    — Caller identity: user
//	SHMEM_CALLER_AGENT   — Caller identity: agent
//	SHMEM_OAUTH_ISSUER   — OIDC issuer; enables per-user login on HTTP transports
//	SHMEM_SERVER_DOMAIN  — Public host (shmem.example.com); MCP is at https://<host>/mcp
//	SHMEM_API_KEY        — Deprecated: one shared bearer token; use keys.json
package main

import (
	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/servermain"
)

// Set by goreleaser ldflags.
var (
	version = "dev"
	commit  = "none"
)

func main() {
	// The server's idle backfill, finding a store fully indexed, removes
	// the nightly build job an earlier version installed for it.
	store.SetRankIndexedHook(indexjob.RemoveForFactsDir)
	servermain.Main(servermain.Options{Version: version, Commit: commit})
}
