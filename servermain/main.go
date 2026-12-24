// Package servermain is the shmem-mcp program, as a package, so that
// builds for a specific identity provider can wrap it.
package servermain

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/migrate"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/warn"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/bearerauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// Options configures a shmem-mcp build.
type Options struct {
	// Version and Commit identify the build (goreleaser ldflags).
	Version, Commit string
	// Build names a build other than the standard one in /health's
	// "build" field (for example, which wrapper commit it came from).
	// Empty, the standard build's, omits the field.
	Build string
	// OIDCProvider adapts per-user sign-in to a specific identity
	// provider (see oidcauth.Provider). Nil follows the standards.
	OIDCProvider oidcauth.Provider
	// BearerProvider has the HTTP transports accept an identity
	// provider's opaque bearer tokens, such as API keys, each mapped to
	// an account in auth.db (see bearerauth.Provider). Nil accepts none.
	BearerProvider bearerauth.Provider
	// Routes adds HTTP endpoints beside MCP (pattern → handler), each
	// enforcing its own auth. It is called once at startup with the
	// account database, which is nil when neither OIDC nor a bearer
	// provider is configured, or when auth.db failed to open (the server
	// logs why). Routes must handle nil, by answering 503, say. The paths
	// /health, /ready and /v1/ping are reserved: a route claiming one,
	// with any method, stops the server at startup.
	Routes func(accounts *accountdb.DB) map[string]http.Handler
}

// Main runs shmem-mcp: the MCP server over stdio or HTTP, or the
// accounts subcommand. cmd/shmem-mcp is the standard build; a build
// for a specific identity provider calls Main with its OIDCProvider.
func Main(o Options) {
	store.SetBinaryVersion(o.Version)
	version, commit := o.Version, o.Commit
	if o.OIDCProvider != nil {
		mcpserver.SetOIDCProvider(o.OIDCProvider)
	}
	if o.Build != "" {
		mcpserver.SetBuild(o.Build)
	}
	if o.BearerProvider != nil {
		mcpserver.SetBearerProvider(o.BearerProvider)
	}
	if o.Routes != nil {
		routes := o.Routes
		mcpserver.SetExtraRoutes(func(accounts *accountdb.DB) map[string]http.Handler {
			m := routes(accounts)
			if err := mcpserver.CheckRoutes(m); err != nil {
				log.Fatalf("Options.Routes: %v", err)
			}
			return m
		})
	}

	// SHMEM_PROJECT is the canonical config mechanism for MCP server
	// instances (one server per project, configured via .mcp.json env).
	// The deprecation that applies to the `shmem` CLI does not apply here.
	projects.SuppressShmemProjectWarning = true

	if err := applyOperatorRoot(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	config.ApplyRootFlag(os.Args[1:])
	config.LoadShmemEnv()
	applyRankBuilds()

	if len(os.Args) > 1 && os.Args[1] == "accounts" {
		if err := runAccounts(os.Stdout, shmemRoot(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "keys" {
		if err := runKeys(os.Stdout, os.Stderr, shmemRoot(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if isCallCommand(os.Args[1:]) {
		log.SetOutput(io.Discard) // the result is the output; server logs would bury it
		exitCall(os.Args[1:], version)
	}

	// migrate [--revert]: bring every account under the root, and the
	// root itself, up to the layout this build uses (or hand them back).
	// Accounts also migrate when first used; this finishes the rest and
	// reports the ones that fail.
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		// --root is read by ApplyRootFlag before this; the flag set
		// is here to accept exactly the forms that honours, and to
		// refuse anything else rather than sweep a root nobody named.
		fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		revert := fs.Bool("revert", false, "")
		fs.Bool("all", false, "")
		named := fs.String("root", "", "")
		if err := fs.Parse(os.Args[2:]); err != nil || fs.NArg() > 0 {
			fmt.Fprintln(os.Stderr, "usage: shmem-mcp migrate [--revert] [--all] [--root DIR]")
			os.Exit(2)
		}
		// SHMEM_ROOT wins over --root everywhere; here that would sweep
		// a root other than the one named, so refuse instead.
		if *named != "" && !sameDir(*named, shmemRoot()) {
			fmt.Fprintf(os.Stderr, "shmem-mcp migrate: --root %s is not the root in use: SHMEM_ROOT is set to %s. Unset SHMEM_ROOT, or drop --root.\n", *named, shmemRoot())
			os.Exit(2)
		}
		if err := migrate.All(os.Stdout, shmemRoot(), *revert); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	transport := flag.String("transport", "stdio", "Transport protocol: stdio, sse, or streamable-http")
	host := flag.String("host", "127.0.0.1", "Bind address for HTTP transports")
	port := flag.Int("port", 8705, "Bind port for HTTP transports")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.String("root", "", "Root directory when SHMEM_ROOT is unset (install pins a custom root here)")
	selfReplaceCheck := flag.Bool(mcpserver.SelfReplaceCheckFlag, false, "Print the session handoff protocol this build can resume, and exit")
	flag.Bool(mcpserver.SelfReplaceListensFlag, false, "With -"+mcpserver.SelfReplaceCheckFlag+": succeed only if this build can take over open listen streams")
	flag.Parse()

	if *showVersion {
		fmt.Printf("shmem-mcp %s (%s)\n", version, commit)
		os.Exit(0)
	}
	if *selfReplaceCheck {
		fmt.Println(mcpserver.SelfReplaceProtocol)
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

	log.Printf("Starting shmem MCP server v%s (transport=%s)", version, *transport)

	if *transport == "stdio" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()

		// A local install fetches a missing embedding model out of band,
		// like the CLI. HTTP servers: see configureHTTPEmbedModel.
		llm.SetModelFetcher(fetchEmbedModel(ctx))
		// Probe an HTTP embedder now, so get_stats reports one that is
		// down before the first recall does.
		go llm.ProbeConfiguredEmbedder(llm.StartupProbeTimeout, true)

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
		var stopOnce sync.Once
		stopBackground := func() {
			stopOnce.Do(func() {
				stopSync()
				<-tickerDone
				disableSync()
				mcpserver.StopRankBackfills()
			})
		}
		err := mcpserver.RunSTDIO(ctx, server, mcpserver.StdioOptions{BeforeReplace: stopBackground})
		stopBackground()
		if err != nil {
			log.Fatalf("Server error: %v", err)
		}
		return
	}

	// HTTP transports (sse or streamable-http). SIGTERM, which service
	// managers and container orchestrators send, stops the server like
	// Ctrl-C. serveCtx outlives the signal, so auth and other background
	// work keep running while in-flight requests finish.
	stopCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	serveCtx, endServe := context.WithCancel(context.Background())
	defer endServe()

	configureHTTPEmbedModel(serveCtx)
	go logEmbedHealth(log.Printf, llm.StartupProbeTimeout)
	apiKey := os.Getenv("SHMEM_API_KEY")
	root := shmemRoot()
	keysFile, err := keysFilePath(root)
	if err != nil {
		log.Fatal(err)
	}

	// Pre-set the shmem root for multi-user servers, so cross-user
	// resolution works as soon as the auth providers populate
	// userRegistry, and so OIDC and API keys can place auth.db and new
	// users' data roots. The keys.json read and userRegistry rebuild
	// happen inside NewHTTPHandler, so nothing is loaded twice here.
	accounts := mcpserver.AccountAuth(keysFile)
	if accounts {
		mcpserver.SetServerRoot(root)
	}
	if *transport == "sse" && accounts {
		log.Fatal(mcpserver.ErrSSEWithAuth)
	}
	if err := checkAuthMarker(root, accounts || apiKey != ""); err != nil {
		log.Fatal(err)
	}

	mcpserver.SetReadyRoot(root)
	handler := mcpserver.NewHTTPHandler(serveCtx, server, *transport, apiKey, keysFile, version)

	addr := net.JoinHostPort(*host, fmt.Sprintf("%d", *port))
	httpServer := &http.Server{
		Addr:    addr,
		Handler: handler,
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("Server error: %v", err)
	}
	log.Printf("Listening on %s", addr)
	drain, grace := shutdownDrain(), shutdownTimeout()
	err = serve(stopCtx, httpServer, ln, drain, grace, func() {
		stopSignals() // a second signal kills the process
		log.Printf("Shutting down: /ready now fails; serving %s more, then waiting up to %s for in-flight requests", drain, grace)
		mcpserver.BeginShutdown()
	})
	mcpserver.StopRankBackfills()
	endServe()
	if err != nil {
		log.Fatalf("Server error: %v", err)
	}
}

// applyOperatorRoot gives an explicit --root on the keys and accounts
// subcommands precedence over SHMEM_ROOT. ApplyRootFlag lets the
// variable win because install writes --root into commands that a
// session's SHMEM_ROOT should override; these subcommands are typed by
// an operator, so a --root there names the root to change, and quietly
// editing another one would be worse than surprising.
func applyOperatorRoot(args []string, note io.Writer) error {
	if len(args) == 0 || (args[0] != "keys" && args[0] != "accounts") {
		return nil
	}
	root, ok := config.RootFlag(args[1:])
	if !ok {
		return nil
	}
	if root == "" {
		return fmt.Errorf("shmem-mcp %s: --root needs a directory", args[0])
	}
	if env := os.Getenv("SHMEM_ROOT"); env != "" && filepath.Clean(env) != filepath.Clean(root) {
		fmt.Fprintf(note, "Using --root %s, not SHMEM_ROOT (%s).\n", root, env)
	}
	return os.Setenv("SHMEM_ROOT", root)
}

// keysFilePath returns the keys file to load: <root>/keys.json when it
// exists, else "". An existing file that can't be stat'd is still
// returned, so the load fails loudly and the server refuses requests
// instead of quietly running without per-key auth.
//
// SHMEM_KEYS_FILE used to name the file; the root now decides it. A
// leftover value pointing at the same file only earns a warning. One
// pointing anywhere else is fatal: ignoring it could leave a server
// that relied on it running with no auth at all.
func keysFilePath(root string) (string, error) {
	path := filepath.Join(root, "keys.json")
	if legacy := os.Getenv("SHMEM_KEYS_FILE"); legacy != "" {
		if filepath.Clean(legacy) != path {
			return "", fmt.Errorf("SHMEM_KEYS_FILE is no longer supported: the keys file is always <root>/keys.json (%s). Move %s there, or set SHMEM_ROOT to its directory, then unset SHMEM_KEYS_FILE", path, legacy)
		}
		log.Printf("SHMEM_KEYS_FILE is no longer needed (the keys file is always %s); unset it", path)
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return path, nil
}

// fetchEmbedModel is the stdio server's model fetcher: the detached
// `shmem admin embed --background` the CLI uses, which also embeds the
// backlog. When there is no shmem CLI beside this binary, or the one found
// is too old to have that command (it exits non-zero; the command itself
// exits 0 even when the download fails), it downloads in this long-lived
// process instead.
func fetchEmbedModel(ctx context.Context) func(model string) {
	return func(model string) {
		c, err := loginflow.StartShmem("admin", "embed", "--background")
		if err != nil {
			go downloadEmbedModel(ctx, model)
			return
		}
		go func() {
			if err := c.Wait(); err != nil {
				log.Printf("shmem admin embed failed (%v); downloading the embedding model in this process", err)
				downloadEmbedModel(ctx, model)
			}
		}()
	}
}

// downloadEmbedModel downloads the embedding model in this process. Recall
// embeds the backlog a budget at a time once it is there.
func downloadEmbedModel(ctx context.Context, model string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := llm.FetchPotionModel(ctx, model); err != nil {
		log.Printf("embedding model download failed (recall stays keyword-only; retried in 30 minutes): %v", err)
		return
	}
	log.Printf("embedding model %s downloaded", model)
}

// logEmbedHealth logs, once at startup, the embedder this server's recalls
// will use: a setting that can't apply (the operator's to fix: callers get
// no note in their results), an HTTP embedder (Ollama, OpenAI) that fails
// or doesn't answer a probe, or embeddings turned off. A missing POTION
// model is configureHTTPEmbedModel's to report. Later failures are logged
// by internal/index when a recall hits them.
func logEmbedHealth(logf func(string, ...any), timeout time.Duration) {
	cfg := llm.EmbedConfigFromEnv()
	h := llm.EmbedHealthFromEnv()
	if note := llm.InferredProviderNote(cfg); note != "" {
		logf("embeddings: %s", note)
	}
	switch {
	case h.Level == llm.EmbedWarn:
		logf("WARNING: %s", h.Message())
		// The first recall's WarnEmbedConfig would print the same text.
		warn.MarkSeen("embedding", "%s", h.Message())
		return
	case cfg.Off:
		logf("embeddings are off (%s); recall is keyword-only", cfg.Reason)
		return
	case h.Level == llm.EmbedNote || strings.EqualFold(cfg.Provider, "potion"):
		return
	}
	// The startup WARNING below reports a failure; no stderr warning too.
	r := llm.ProbeConfiguredEmbedder(timeout, false)
	switch {
	case !r.Ran:
	case !r.Answered:
		logf("WARNING: embeddings (%s): no answer within %s; while it stays like this each recall waits up to %s per embedding call before falling back to keyword search",
			h.Label, timeout, llm.EmbedHTTPTimeout)
	case r.Err != nil:
		logf("WARNING: %s", llm.EmbedHealthFromEnv().Message())
	default:
		logf("embeddings: %s answers", h.Label)
	}
}

// configureHTTPEmbedModel decides what an HTTP server does about a missing
// potion model. A model someone configured (SHMEM_EMBED_MODEL) downloads
// in this process in the background, as configured servers always got it
// on first use. The built-in default does not: a server shouldn't start
// fetching 125 MB because the default changed, so it logs once how to get
// the model or turn embeddings off, and recall runs keyword-only.
func configureHTTPEmbedModel(ctx context.Context) {
	cfg := llm.EmbedConfigFromEnv()
	if cfg.Off || !strings.EqualFold(cfg.Provider, "potion") {
		return
	}
	e := llm.EmbedderFromEnv()
	if e == nil || llm.EmbedderReady(e) {
		return
	}
	if !cfg.Default {
		if !llm.AutoFetchAllowed() {
			// logEmbedHealth logs this one as a WARNING.
			return
		}
		log.Printf("embedding model %s is not downloaded; downloading it in the background on first recall (recall is keyword-only until then)", cfg.Label())
		llm.SetModelFetcher(func(model string) { go downloadEmbedModel(ctx, model) })
		return
	}
	log.Printf("embedding model %s (the default) is not downloaded, so recall is keyword-only. Run `shmem admin embed` with this server's environment to download it and embed the store, or set SHMEM_EMBED_MODEL=potion-retrieval-32M to have this server download it, or SHMEM_EMBED_MODEL=off to turn embeddings off", cfg.Label())
}

// rankBuildsEnv sets how many stores may build their ranking index in the
// background at once (store.SetRankBackgroundBuilds): 1 by default, 0 for
// none, leaving old facts to shmem admin index-build.
const rankBuildsEnv = "SHMEM_RANK_BUILDS"

func applyRankBuilds() {
	v := os.Getenv(rankBuildsEnv)
	if v == "" {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		log.Printf("%s=%q is not a number of builds (0 or more); keeping the default", rankBuildsEnv, v)
		return
	}
	store.SetRankBackgroundBuilds(n)
}

// sameDir reports whether a and b name one directory.
func sameDir(a, b string) bool {
	if aa, err := filepath.Abs(a); err == nil {
		a = aa
	}
	if bb, err := filepath.Abs(b); err == nil {
		b = bb
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}
