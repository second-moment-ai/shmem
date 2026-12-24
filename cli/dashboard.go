package cli

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/dashboard"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// dashboardPullInterval is how often the dashboard re-pulls from the
// default remote in hosted mode. The dashboard is a passive viewer, so
// near-real-time freshness isn't required; 30s keeps it current without
// hammering the remote (each pull is a bounded catch-up, see
// pullIfHosted).
const dashboardPullInterval = 30 * time.Second

func newDashboardCmd() *cobra.Command {
	var port int
	var openInBrowser bool
	var startProject string

	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "Start the web dashboard",
		Long:  "Starts a local web server with an interactive dashboard for exploring shmem data.",
		RunE: func(cmd *cobra.Command, args []string) error {
			routingLLM := getLLM()
			qaLLM := getQALLM(routingLLM)

			// Default the project dropdown to "All projects" (empty),
			// mirroring `shmem ask` which queries the unified DB across
			// every tag. Users can scope to a specific project via the
			// dropdown, or start scoped via --project.
			srv := dashboard.NewServer(routingLLM, qaLLM, startProject)
			// Probe an HTTP embedder now, so the banner shows one that is
			// down before the first recall does.
			go llm.ProbeConfiguredEmbedder(llm.StartupProbeTimeout, true)
			tok, err := dashboard.LoadOrCreateToken()
			if err != nil {
				return fmt.Errorf("dashboard token: %w", err)
			}
			srv.SetToken(tok)

			// Hosted-mode: keep the local DB fresh from the remote so the
			// dashboard shows hosted data, not a stale local copy. Like
			// `shmem ask`'s pullIfHosted, but the dashboard is long-lived
			// and reads from disk on every request, so we pull once
			// synchronously (so the first page load reflects the remote)
			// then periodically in the background. Shares srv's DB cache
			// so the pull loop and the API handlers agree on one in-memory
			// index instead of each rebuilding it independently.
			stopPull := startDashboardPull(srv.DBCache(), routingLLM)
			defer stopPull()
			// The cache runs the store's idle ranking backfill; stop it
			// between batches on the way out.
			if c := srv.DBCache(); c != nil {
				defer c.StopBackfill()
			}

			addr := fmt.Sprintf("127.0.0.1:%d", port)
			url := fmt.Sprintf("http://%s", addr)
			label := startProject
			if label == "" {
				label = "all"
			}
			// The link carries the dashboard token once; the browser keeps
			// a cookie after that, so later visits (and shmem ask's
			// citation links) need only the plain URL.
			openURL := srv.OpenURL(url)
			fmt.Printf("shmem dashboard: %s (project: %s)\n", openURL, label)
			// Recorded so shmem ask can link its citations here.
			defer dashboard.RecordRunning(url)()

			if openInBrowser {
				reportBrowserOpen(openURL)
			}

			// Serve until interrupted, then shut down in order so the
			// deferred cleanup runs and the server is told to drop the
			// dashboard's sharing session, which it never expires.
			hs := &http.Server{Addr: addr, Handler: srv}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			served := make(chan error, 1)
			go func() { served <- hs.ListenAndServe() }()
			select {
			case err := <-served:
				dashboard.CloseSharing()
				return err
			case <-ctx.Done():
			}
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = hs.Shutdown(sctx)
			dashboard.CloseSharing()
			return nil
		},
	}

	cmd.Flags().IntVar(&port, "port", 8706, "Port to listen on")
	cmd.Flags().BoolVar(&openInBrowser, "open", false, "Open dashboard in browser")
	cmd.Flags().StringVar(&startProject, "project", "", "Start the dashboard scoped to this project tag (default: all projects)")

	return cmd
}

// startDashboardPull keeps the on-disk DB current with the default
// remote while the dashboard runs. It does one synchronous pull up front
// so the first page load reflects hosted data, then re-pulls on a ticker.
// When no remote is configured it is a no-op and returns immediately, so
// local-only users pay nothing.
//
// cache is the dashboard server's own DB cache (may be nil if cache init
// failed at startup). Pulling through it — instead of a fresh db.Open()
// every tick — avoids rebuilding the keyword + temporal indexes from a
// full table scan every dashboardPullInterval, which at 100k+ facts costs
// seconds of CPU and a multi-hundred-MB-to-GB allocation each time; on a
// long-running process that churn shows up as ever-climbing RSS since Go
// doesn't promptly hand freed heap pages back to the OS. When cache is
// nil, routingLLM backs the uncached fallback path (parity with how
// dashboard.Server.openMemDB degrades).
//
// Returns a stop function the caller should defer to halt the background
// goroutine on shutdown.
func startDashboardPull(cache *db.Cache, routingLLM llm.LLM) func() {
	if !hostedEnabled() {
		return func() {}
	}

	if store, err := remotes.Load(); err == nil {
		if r, ok := store.DefaultRemote(); ok {
			fmt.Printf("shmem dashboard: hosted mode — syncing from %s every %s\n", r.URL, dashboardPullInterval)
		}
	}

	pull := func() {
		if cache != nil {
			memDB, release, err := cache.Get()
			if err != nil {
				fmt.Fprintf(os.Stderr, "warning: dashboard hosted pull skipped (open DB: %v)\n", err)
				return
			}
			defer release()
			// memDB is owned by cache — do not Close it here.
			pullIfHosted(memDB) // bounded timeout + silent local fallback inside
			// PullThenRead writes through this same connection, which
			// doesn't bump PRAGMA data_version — mark dirty explicitly so
			// the next API request reloads and sees the pulled facts.
			cache.MarkDirty()
			return
		}

		memDB, err := db.Open(projects.GetActiveDBPath(), routingLLM, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: dashboard hosted pull skipped (open DB: %v)\n", err)
			return
		}
		defer memDB.Close()
		pullIfHosted(memDB) // bounded timeout + silent local fallback inside
	}

	pull() // initial synchronous catch-up before the first request lands

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(dashboardPullInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pull()
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}
