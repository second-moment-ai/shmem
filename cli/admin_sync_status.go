package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// `shmem admin sync-status` is the diagnostic one-shot for hosted-mode
// users. Surfaces what someone debugging a sync issue needs to see all
// at once: configured remote, sync cursor, pending queue state, and
// remote reachability. Spec-clue from Jon's first-week debugging — he
// kept asking "is the remote reachable, what's my cursor, and how
// many writes are queued" separately; this consolidates.

func newSyncStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync-status",
		Short: "Show hosted-mode sync cursor, queue stats, and remote reachability",
		Long: `Diagnostic snapshot for hosted-mode sync. Prints:
  - Default remote (URL, redacted token, when added)
  - Sync cursor (last fact timestamp this client knows about)
  - Pending-write queue stats (count, retried, oldest, last error)
  - Best-effort remote reachability probe (connect + initialize)

No-op with an explainer when no remote is configured.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSyncStatus()
		},
	}
	return cmd
}

func runSyncStatus() error {
	store, err := remotes.Load()
	if err != nil {
		return fmt.Errorf("load remotes: %w", err)
	}
	r, ok := store.DefaultRemote()
	if !ok {
		fmt.Println("No default remote configured.")
		fmt.Println("Add one with: shmem remote add origin <url> --token <token>")
		return nil
	}

	fmt.Println("Remote")
	fmt.Printf("  name:   %s\n", r.Name)
	fmt.Printf("  url:    %s\n", r.URL)
	fmt.Printf("  token:  %s\n", r.RedactedToken())
	fmt.Printf("  added:  %s\n", r.AddedAt.Format(time.RFC3339))

	// Cursor — read straight from state.json without going through
	// SyncedMemoryDB, since that requires a remote connection.
	syncDir, dirErr := hostedDir(".sync")
	if dirErr == nil {
		if state, sErr := sync.LoadState(syncDir, r.URL); sErr == nil {
			fmt.Println()
			fmt.Println("Cursor")
			if state.LastSync.IsZero() {
				fmt.Println("  last_sync: (never — first pull uses 30-day catch-up window)")
			} else {
				fmt.Printf("  last_sync: %s (%s ago)\n",
					state.LastSync.Format(time.RFC3339),
					time.Since(state.LastSync).Truncate(time.Second))
			}
		} else {
			fmt.Printf("  WARN: couldn't read sync state: %v\n", sErr)
		}
	}

	// Queue stats
	queueDir, qDirErr := hostedDir("pending")
	if qDirErr == nil {
		queue, qErr := pending.Open(queueDir)
		if qErr == nil {
			defer queue.Close()
			if stats, statsErr := queue.Stats(); statsErr == nil {
				fmt.Println()
				fmt.Println("Pending queue")
				fmt.Printf("  pending:    %d\n", stats.Pending)
				fmt.Printf("  retried:    %d (>=1 failed delivery attempt)\n", stats.Retried)
				if !stats.OldestQueue.IsZero() {
					fmt.Printf("  oldest:     %s (%s ago)\n",
						stats.OldestQueue.Format(time.RFC3339),
						time.Since(stats.OldestQueue).Truncate(time.Second))
				}
				if stats.LastError != "" {
					fmt.Printf("  last_error: %s\n", stats.LastError)
				}
				if stats.Pending > 0 {
					fmt.Println()
					fmt.Printf("  Drain with: shmem push%s\n", drainHint(r.Name, stats.Pending))
				}
			}
		}
	}

	// Remote reachability — short timeout, best-effort. Connect attempts
	// the full MCP initialize handshake, so success means auth works too.
	fmt.Println()
	fmt.Println("Reachability")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, connErr := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	if connErr != nil {
		fmt.Printf("  status: UNREACHABLE — %v\n", connErr)
		fmt.Println("  (writes still queue locally and will sync when the remote comes back)")
		return nil
	}
	_ = conn.Close()
	fmt.Printf("  status: OK (initialize handshake succeeded)\n")
	return nil
}

// drainHint suggests a non-default flag when the queue is large enough
// that a vanilla `shmem push` might run into the 10-minute deadline on
// a slow link.
func drainHint(remoteName string, pending int) string {
	tail := ""
	if remoteName != "origin" && remoteName != "" {
		tail = " " + remoteName
	}
	if pending > 2000 {
		return tail + " --timeout 30m"
	}
	return tail
}
