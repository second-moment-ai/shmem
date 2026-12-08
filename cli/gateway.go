package cli

// Live ingest from agentgateway.
//
// agentgateway exports access logs as OTel LogRecords over OTLP. Pointing
// `frontendPolicies.accessLog.otlp` at this receiver streams every observed
// request into shmem with no collector in between:
//
//	frontendPolicies:
//	  accessLog:
//	    otlp:
//	      host: shmem-ingest.internal:4318
//	      protocol: http
//	      path: /v1/logs
//
// Deployments that already fan out to Langfuse or Datadog keep their
// collector and add shmem as a second exporter; the receiver is the same.
//
// What arrives is whatever the operator's CEL field bundle exports. Records
// carrying no conversation or tool content — initialize, tools/list, plain
// HTTP — are counted and dropped rather than stored as empty facts.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/gateway"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/otlp"
	"github.com/second-moment-ai/shmem/internal/projects"
)

const maxOTLPBody = 32 << 20 // 32MiB; agentgateway batches are far smaller

func newGatewayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Ingest agent traffic from an agent gateway",
		Long: `Ingest agent traffic observed by an agent gateway.

Agent gateways (agentgateway, and others speaking OTLP) already proxy every
LLM call and MCP tool call an organization's agents make. Pointing one at
shmem captures memory centrally, with no per-machine hooks to install.

  shmem gateway serve                       # live OTLP receiver on :4318
  shmem import --from agentgateway --db …   # backfill from the request log`,
	}
	cmd.AddCommand(newGatewayServeCmd())
	return cmd
}

func newGatewayServeCmd() *cobra.Command {
	var (
		addr          string
		path          string
		project       string
		includeSystem bool
		token         string
		verbose       bool
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Receive OTLP access logs from an agent gateway and store them as memories",
		Long: `Run an OTLP/HTTP logs receiver that turns gateway access logs into memories.

Point agentgateway's access-log exporter at this address:

  frontendPolicies:
    accessLog:
      otlp:
        host: <this-host>:4318
        protocol: http
        path: /v1/logs

Identity comes from the gateway. Whatever your CEL field bundle exports as
shmem_identity and shmem_team is stored as the fact's caller and group; every
other attribute is preserved under a gw.* metadata key. The gateway has no
native notion of a project, so a project tag is only applied if one is
carried in the attributes (or forced with --project).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGatewayServe(addr, path, project, token, includeSystem, verbose)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:4318", "Address to listen on")
	cmd.Flags().StringVar(&path, "path", "/v1/logs", "OTLP logs path")
	cmd.Flags().StringVarP(&project, "project", "p", "", "Force a project tag on every ingested fact")
	cmd.Flags().StringVar(&token, "token", "", "Require this bearer token (default: $SHMEM_INGEST_TOKEN; unauthenticated if unset)")
	cmd.Flags().BoolVar(&includeSystem, "include-system", false, "Store system-role prompt messages too")
	cmd.Flags().BoolVar(&verbose, "verbose", false, "Log every stored fact")
	return cmd
}

// ingestor owns the write path. The gateway can deliver concurrently, so a
// mutex serializes DB access and the deduper.
type ingestor struct {
	mu      sync.Mutex
	memDB   *db.MemoryDB
	dedup   *gateway.Deduper
	opt     gateway.Options
	verbose bool

	records, facts, skipped, redacted, dupes int
}

func runGatewayServe(addr, path, project, token string, includeSystem, verbose bool) error {
	if token == "" {
		token = os.Getenv("SHMEM_INGEST_TOKEN")
	}
	dbPath := projects.GetActiveDBPath()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open memory db at %s: %w", dbPath, err)
	}
	defer memDB.Close()
	// A long-running receiver: index the ranking backlog while idle.
	defer db.StartRankBackfill(dbPath)()

	ing := &ingestor{
		memDB:   memDB,
		dedup:   gateway.NewDeduper(),
		opt:     gateway.Options{IncludeSystem: includeSystem, Project: project},
		verbose: verbose,
	}
	// Seed from what is already stored so a restart does not re-ingest the
	// history the gateway happens to re-send.
	if all, err := memDB.Store.All(); err == nil {
		for _, f := range all {
			ing.dedup.Seed(f.DedupKey)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc(path, ing.handleLogs(token))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ing.mu.Lock()
		defer ing.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]int{
			"records": ing.records, "facts": ing.facts,
			"skipped": ing.skipped, "duplicates": ing.dupes, "redacted": ing.redacted,
		})
	})

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	fmt.Printf("shmem gateway: listening on http://%s%s\n", addr, path)
	fmt.Printf("  storing into %s\n", dbPath)
	if token == "" {
		fmt.Println("  WARNING: no token set — any process that can reach this port can write memories.")
		fmt.Println("           set --token or $SHMEM_INGEST_TOKEN, and keep the port off the public network.")
	}
	if project != "" {
		fmt.Printf("  forcing project=%s on every fact\n", project)
	}
	fmt.Println("  stats: curl http://" + addr + "/healthz")

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case <-sigCh:
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)

	ing.mu.Lock()
	defer ing.mu.Unlock()
	fmt.Printf("\nreceived %d records, stored %d facts (%d without content, %d duplicate, %d redacted)\n",
		ing.records, ing.facts, ing.skipped, ing.dupes, ing.redacted)
	if err := ing.memDB.Save(); err != nil {
		return fmt.Errorf("save: %w", err)
	}
	return nil
}

func (i *ingestor) handleLogs(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// A browser is never an OTLP exporter, but any page the user
		// visits can aim a request here, and what lands is stored as the
		// user's own memory. Browsers always send Origin on such a
		// request and exporters don't, so refuse it; and require the
		// OTLP protobuf content type, which a page can only send after a
		// CORS preflight this endpoint never answers.
		if r.Header.Get("Origin") != "" {
			http.Error(w, "requests from a browser are not accepted", http.StatusForbidden)
			return
		}
		if token != "" && !bearerEquals(r.Header.Get("Authorization"), token) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ct := r.Header.Get("Content-Type")
		if mt, _, _ := mime.ParseMediaType(ct); mt != "application/x-protobuf" && mt != "application/protobuf" {
			if strings.Contains(ct, "json") {
				// OTLP/JSON is legal but agentgateway sends protobuf; refuse
				// loudly rather than silently storing nothing.
				http.Error(w, "OTLP/JSON is not supported yet; configure protocol: http (protobuf)", http.StatusUnsupportedMediaType)
				return
			}
			http.Error(w, "send OTLP/HTTP protobuf (Content-Type: application/x-protobuf)", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxOTLPBody))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		recs, err := otlp.Decode(body)
		if err != nil {
			fmt.Fprintf(os.Stderr, "shmem gateway: decode failed (%d bytes, content-type %q): %v\n", len(body), ct, err)
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		i.ingest(recs)
		// OTLP expects an ExportLogsServiceResponse; an empty protobuf
		// message is a valid "everything accepted".
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}
}

func bearerEquals(header, token string) bool {
	got := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	// Length-independent comparison is unnecessary here — the token is a
	// deployment secret, not a per-request credential — but cheap.
	if len(got) != len(token) {
		return false
	}
	var diff byte
	for k := 0; k < len(got); k++ {
		diff |= got[k] ^ token[k]
	}
	return diff == 0
}

func (i *ingestor) ingest(recs []otlp.Record) {
	i.mu.Lock()
	defer i.mu.Unlock()

	for _, raw := range recs {
		i.records++
		rec := gateway.FromOTLP(raw)
		facts := rec.ToFacts(i.dedup, i.opt)
		if len(facts) == 0 {
			i.skipped++
			continue
		}
		for _, f := range facts {
			matcher, err := ignore.LoadForProjectTag(f.Project)
			if err != nil {
				matcher = ignore.Builtin() // a broken file still gets the built-in rules
			}
			content, err := matcher.Apply(f.Content)
			if err != nil || strings.TrimSpace(content) == "" {
				i.redacted++
				continue
			}
			f.Content = content
			// dedup_key carries a unique partial index, so a repeat insert
			// would fail the write rather than fold. Check first.
			if existing, err := i.memDB.Store.FindByDedupKey(f.DedupKey); err == nil && existing != nil {
				i.dupes++
				continue
			}
			if _, err := i.memDB.InsertFact(f); err != nil {
				// Release the key so the next request, which re-sends this
				// turn, gets another chance to store it.
				i.dedup.Undo(f.DedupKey)
				fmt.Fprintf(os.Stderr, "shmem gateway: insert failed: %v\n", err)
				continue
			}
			i.facts++
			if i.verbose {
				fmt.Printf("  + [%s] %s %s\n", f.Source, f.CallerUser, gwFirstLine(f.Content, 72))
			}
		}
	}
	// Persist incrementally: a gateway receiver is long-lived and a crash
	// should not lose the window since startup.
	if err := i.memDB.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "shmem gateway: save failed: %v\n", err)
	}
}

func gwFirstLine(s string, n int) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}
