package cli

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
)

// EmbedFetchCommand is the detached command a process starts when the
// embedding model is missing: it downloads the model, then embeds the
// store's backlog, outside the life of the read that found it missing.
var EmbedFetchCommand = []string{"admin", "embed", "--background"}

// SpawnEmbedFetch is the CLI's model fetcher (see llm.SetModelFetcher): a
// detached EmbedFetchCommand, so a short-lived command neither waits on a
// ~125 MB download nor abandons one halfway.
func SpawnEmbedFetch(string) {
	_ = loginflow.SpawnShmem(EmbedFetchCommand...)
}

// SpawnRankBackfill is the CLI's ranking backfill spawner (see
// store.SetRankBackfillSpawner): a detached `shmem admin rank-backfill`,
// so a hook's write never waits on merging the ranking index's pending
// facts. A failed spawn is retried after store.RankBackfillSpawnGap.
func SpawnRankBackfill(dir string) {
	_ = loginflow.SpawnShmem("admin", "rank-backfill", "--dir", dir)
}

// removeIndexBuildJobFor is the CLI's store.SetRankIndexedHook: a
// background build (a detached drain, or the idle backfill of the
// dashboard or gateway) that finds the store at the facts directory dir
// fully indexed removes a nightly job an earlier version installed for
// it, and the store's reminder stamp. Without a job that is a failed
// open of the job file.
func removeIndexBuildJobFor(dir string) { indexjob.Remove(filepath.Dir(dir)) }

// newRankBackfillCmd is the detached process SpawnRankBackfill starts.
// Hidden: nothing else should need to run it.
func newRankBackfillCmd() *cobra.Command {
	var dir string
	cmd := &cobra.Command{
		Use:    "rank-backfill",
		Short:  "Merge and index the ranking index's backlog in the background",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if dir == "" {
				return fmt.Errorf("--dir is required")
			}
			// No one reads its output, and a failure is retried by the
			// next write that finds the work left.
			_ = store.DrainRankBackfill(dir)
			return nil
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "the store's facts directory")
	return cmd
}

// embedFetchTimeout bounds the model download.
const embedFetchTimeout = 30 * time.Minute

func newEmbedCmd() *cobra.Command {
	var background bool
	cmd := &cobra.Command{
		Use:   "embed",
		Short: "Download the embedding model and embed facts that have no vector yet",
		Long: `Builds the embedding index in the foreground: downloads the embedding
model if it is not on disk yet (potion-retrieval-32M, ~125 MB from
huggingface.co, once), then embeds every fact that has no vector. It
first finishes the ranking index (each fact's identifiers and word
counts, which ask's reranker and identifier links read) for facts
stored before it existed.

You don't need to run this. Without it, the model downloads in the
background the first time a recall needs it, and each recall spends up to
half a second on the backlog, running keyword-only until the model is there. Run it to
fill the index now, after importing a large history, or on a machine that
can't download in the background (SHMEM_EMBED_DOWNLOAD=off).

'shmem admin status' shows how much of the store is embedded.
SHMEM_EMBED_MODEL=off turns embeddings off.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if background {
				// The detached fetch has no one to report to, and the
				// process that started it reads a failing exit as "this
				// binary has no such command" and downloads itself, so a
				// failed download (offline, say) exits 0. It is retried
				// later; `shmem admin status` says it hasn't finished.
				_ = runEmbed(io.Discard, projects.GetActiveDBPath())
				return nil
			}
			return runEmbed(cmd.OutOrStdout(), projects.GetActiveDBPath())
		},
	}
	cmd.Flags().BoolVar(&background, "background", false, "Run quietly, as the detached fetch a recall starts")
	_ = cmd.Flags().MarkHidden("background")
	return cmd
}

// runEmbed indexes for ranking the facts that are not yet (see
// store.FactStore.IndexRanking), fetches the configured embedder's model
// if needed, then embeds every fact in the store at dbPath that has no
// vector.
func runEmbed(w io.Writer, dbPath string) error {
	// Best effort, as on every write: a ranking-index failure must not
	// keep the model from downloading or the store from being embedded.
	if err := runRankIndex(w, dbPath); err != nil {
		fmt.Fprintf(w, "Indexing facts for ranking failed (a running MCP server or dashboard retries it while idle): %v\n", err)
	}
	cfg := llm.EmbedConfigFromEnv()
	if cfg.Off {
		fmt.Fprintf(w, "Embeddings are off (%s); nothing to do.\n", cfg.Reason)
		return nil
	}
	e := llm.EmbedderFromEnv()
	if e == nil {
		return fmt.Errorf("embedder %s could not be created", cfg.Label())
	}
	if !llm.EmbedderReady(e) {
		fmt.Fprintf(w, "Downloading the %s model (once; ~125 MB)...\n", cfg.Label())
		ctx, cancel := context.WithTimeout(context.Background(), embedFetchTimeout)
		defer cancel()
		if err := llm.FetchEmbedder(ctx, e); err != nil {
			return err
		}
	}

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer memDB.Close()

	start := time.Now()
	last := time.Now()
	n, err := memDB.BackfillEmbeddings(func(done, total int) {
		if time.Since(last) >= 2*time.Second {
			fmt.Fprintf(w, "  %d/%d embedded\n", done, total)
			last = time.Now()
		}
	})
	if err != nil {
		return fmt.Errorf("embed facts: %w", err)
	}
	facts, _ := memDB.Len()
	have, _ := memDB.Store.CountVectors(memDB.EmbeddingModel())
	fmt.Fprintf(w, "Embedded %d facts in %s; %d/%d facts have vectors (%s).\n",
		n, time.Since(start).Round(time.Millisecond), have, facts, cfg.Label())
	return nil
}

// runRankIndex indexes every fact of the store at dbPath that the ranking
// index (identifiers and word statistics) does not cover yet, as shmem
// admin index-build does (store.FactStore.BuildRankIndex), without asking.
// Each write indexes its own facts; the rest is otherwise left to the
// idle backfill of a long-running process (store.StartRankBackfill).
func runRankIndex(w io.Writer, dbPath string) error {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer memDB.Close()
	// The whole build's work, not just the ranking backlog: the session
	// backfill may be left with no ranking backlog.
	est, err := memDB.Store.EstimateUpgrade(false)
	if err != nil {
		return err
	}
	if est.Empty() {
		return nil
	}
	start := time.Now()
	done, err := memDB.Store.BuildRankIndex(context.Background(), nil)
	if err != nil {
		return err
	}
	if done {
		indexjob.Remove(dbPath)
	}
	if est.RankFacts > 0 {
		fmt.Fprintf(w, "Indexed %d facts for ranking in %s.\n", est.RankFacts, time.Since(start).Round(time.Millisecond))
	}
	return nil
}
