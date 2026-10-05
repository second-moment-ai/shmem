// Command shmem-mcp runs the shmem MCP server.
//
// Usage:
//
//	shmem-mcp                                          # STDIO transport (default)
//	shmem-mcp --transport streamable-http              # HTTP transport
//	shmem-mcp --transport sse --port 9000              # SSE on custom port
//	SHMEM_API_KEY=secret shmem-mcp --transport streamable-http  # HTTP with auth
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
//	SHMEM_API_KEY        — Bearer token for HTTP transports (optional)
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// Set by goreleaser ldflags.
var (
	version = "dev"
	commit  = "none"
)

func main() {
	// SHMEM_PROJECT is the canonical config mechanism for MCP server
	// instances (one server per project, configured via .mcp.json env).
	// The deprecation that applies to the `shmem` CLI does not apply here.
	projects.SuppressShmemProjectWarning = true

	config.LoadShmemEnv()

	transport := flag.String("transport", "stdio", "Transport protocol: stdio, sse, or streamable-http")
	host := flag.String("host", "127.0.0.1", "Bind address for HTTP transports")
	port := flag.Int("port", 8705, "Bind port for HTTP transports")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("shmem-mcp %s (%s)\n", version, commit)
		os.Exit(0)
	}

	log.SetOutput(os.Stderr)
	log.SetFlags(log.Ldate | log.Ltime | log.Lmsgprefix)
	log.SetPrefix("shmem-mcp: ")

	switch *transport {
	case "stdio", "sse", "streamable-http":
		// valid
	default:
		fmt.Fprintf(os.Stderr, "Unknown transport %q (expected stdio, sse, or streamable-http)\n", *transport)
		os.Exit(1)
	}

	mcpserver.ValidateLLMConfig()
	l := mcpserver.GetLLM()
	server := mcpserver.NewServer(l, version, *transport != "stdio")

	// Telemetry: daily anonymous heartbeat
	telemetry.Version = version
	mcpserver.SendHeartbeat(l)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	log.Printf("Starting shmem MCP server v%s (transport=%s)", version, *transport)

	if *transport == "stdio" {
		// STDIO is a local install serving the user's own database:
		// when a hosted remote is configured, keep that replica current
		// (pre-read pulls plus a background ticker). The HTTP branch
		// below is the hosted server and never syncs.
		disableSync := mcpserver.EnableLocalSync()
		syncCtx, stopSync := context.WithCancel(ctx)
		tickerDone := make(chan struct{})
		go func() {
			defer close(tickerDone)
			mcpserver.RunSyncTicker(syncCtx, 0)
		}()
		err := mcpserver.RunSTDIO(ctx, server)
		stopSync()
		<-tickerDone
		disableSync()
		if err != nil {
			log.Fatalf("Server error: %v", err)
		}
		return
	}

	// HTTP transports (sse or streamable-http)
	apiKey := os.Getenv("SHMEM_API_KEY")
	keysFile := os.Getenv("SHMEM_KEYS_FILE")
	if keysFile == "" {
		// Default: ~/.shmem/keys.json
		if home, err := os.UserHomeDir(); err == nil {
			candidate := home + "/.shmem/keys.json"
			if _, err := os.Stat(candidate); err == nil {
				keysFile = candidate
			}
		}
	}

	// Pre-set the shmem root for multi-user servers, so cross-user
	// resolution works as soon as the auth providers populate
	// userRegistry, and so OIDC can place auth.db and new users' data
	// roots. The keys.json read and userRegistry rebuild happen inside
	// NewHTTPHandler, so nothing is loaded twice here.
	if _, oidcOn := oidcauth.ConfigFromEnv(); keysFile != "" || oidcOn {
		shmemRoot := os.Getenv("SHMEM_ROOT")
		if shmemRoot == "" {
			if home, err := os.UserHomeDir(); err == nil {
				shmemRoot = home + "/.shmem"
			}
		}
		mcpserver.SetServerRoot(shmemRoot)
	}

	handler := mcpserver.NewHTTPHandler(ctx, server, *transport, apiKey, keysFile, version)

	addr := net.JoinHostPort(*host, fmt.Sprintf("%d", *port))
	httpServer := &http.Server{
		Addr:    addr,
		Handler: handler,
	}

	// Graceful shutdown on interrupt
	go func() {
		<-ctx.Done()
		log.Println("Shutting down...")
		httpServer.Close()
	}()

	log.Printf("Listening on %s", addr)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Server error: %v", err)
	}
}
