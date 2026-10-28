package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
)

// `shmem admin queue` — inspection + manual operation on the
// hosted-mode pending-write queue. No-op (with explainer) when no
// remote is configured. `shmem push` / `shmem pull` are the
// preferred way to manually trigger a sync; this command is for
// debugging when the queue gets stuck.

func newQueueCmd() *cobra.Command {
	var flush bool
	var clear bool
	var tailLog bool

	cmd := &cobra.Command{
		Use:   "queue",
		Short: "Inspect or operate on the hosted-mode pending-write queue",
		Long: `Inspect the pending-write queue used by hosted-mode shmem clients
to buffer writes when the remote is unreachable.

By default: prints pending count, retried count, oldest entry, last
error. Flags drive specific actions:

  --flush     synchronously push every pending fact to the remote
              (prefer: shmem push)
  --clear     drop every queued entry (destructive)
  --tail-log  print the queue's warning log

No-op with a brief explainer when no remote is configured. Configure
one with: shmem remote add origin <url> --token <token>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdminQueue(flush, clear, tailLog)
		},
	}
	cmd.Flags().BoolVar(&flush, "flush", false, "Synchronously push every pending entry to the remote")
	cmd.Flags().BoolVar(&clear, "clear", false, "Drop every queued entry (destructive)")
	cmd.Flags().BoolVar(&tailLog, "tail-log", false, "Print recent warnings from the queue log")
	return cmd
}

func runAdminQueue(flush, clear, tailLog bool) error {
	if !hostedEnabled() {
		fmt.Println("Hosted mode is not configured (no default remote in ~/.shmem/remotes.json).")
		fmt.Println("The pending queue only exists when shmem is wired to a remote server.")
		fmt.Println()
		fmt.Println("Configure with: shmem remote add origin <url> --token <token>")
		return nil
	}

	queueDir, err := hostedDir("pending")
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	queue, err := pending.Open(queueDir)
	if err != nil {
		return fmt.Errorf("open queue: %w", err)
	}
	defer queue.Close()

	if clear {
		n, err := queue.Clear()
		if err != nil {
			return fmt.Errorf("clear: %w", err)
		}
		fmt.Printf("Cleared %d pending entries.\n", n)
		return nil
	}

	if tailLog {
		logPath := filepath.Join(queueDir, "log.jsonl")
		if data, err := os.ReadFile(logPath); err == nil {
			fmt.Print(string(data))
		} else {
			fmt.Println("(no log entries)")
		}
		return nil
	}

	if flush {
		memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
		if err != nil {
			return fmt.Errorf("open local DB: %w", err)
		}
		defer memDB.Close()
		synced, closer := openHostedSync(memDB)
		if synced == nil {
			return fmt.Errorf("hosted mode failed to initialize; check earlier warnings")
		}
		defer closer()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := synced.FlushPending(ctx)
		if errors.Is(err, remotedb.ErrUnauthorized) {
			return remoteRefusedError("", err)
		}
		if res.Dropped > 0 {
			fmt.Printf("Flush: sent=%d failed=%d skipped=%d dropped=%d\n", res.Sent, res.Failed, res.Skipped, res.Dropped)
		} else {
			fmt.Printf("Flush: sent=%d failed=%d skipped=%d\n", res.Sent, res.Failed, res.Skipped)
		}
		if err != nil {
			return err
		}
		return nil
	}

	// Default: status display.
	stats, err := queue.Stats()
	if err != nil {
		return fmt.Errorf("stats: %w", err)
	}
	fmt.Printf("Pending writes:  %d\n", stats.Pending)
	fmt.Printf("Retried (>=1):   %d\n", stats.Retried)
	if !stats.OldestQueue.IsZero() {
		fmt.Printf("Oldest entry:    %s (%s ago)\n", stats.OldestQueue.Format(time.RFC3339), time.Since(stats.OldestQueue).Truncate(time.Second))
	}
	if stats.LastError != "" {
		fmt.Printf("Last error:      %s\n", stats.LastError)
	}
	fmt.Printf("Queue file:      %s\n", queue.Path())
	if stats.Pending > 0 {
		fmt.Println()
		fmt.Println("Run `shmem push` to drain the queue to the remote.")
	}
	return nil
}
