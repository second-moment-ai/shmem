package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// `shmem pull` is the manual force-sync verb for reads. Modes:
//
//   default:    pull facts written on the remote since the last sync
//               cursor, then sweep the projects shared with you — the
//               same path the lazy pull-on-read uses, eagerly invoked.
//   --all:      pull every fact on the remote, page by page,
//               ignoring the cursor. Use after restoring from a
//               local backup or bootstrapping a fresh machine.
//   --project:  pull one project from the start. Your own project
//               lands under its tag; one shared with you (OWNER/NAME)
//               is swept exactly as the background sweep would.

func newPullCmd() *cobra.Command {
	var all, background, history bool
	var project string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "pull [remote]",
		Short: "Force-sync remote facts into the local DB",
		Long: `Manually pull remote facts. With no flags, fetches your own facts
written since the last sync cursor, then sweeps every project shared
with you: new facts in those projects are mirrored locally, and facts
their owners unshared or deleted are removed. This is the same sync
that CLI reads, a local shmem-mcp's read tools and background ticker,
and the prompt hook run automatically; ` + "`shmem pull`" + ` just runs it
now, waiting for any sync already in progress to finish first.

With --all, walks your entire remote dataset from time 0 — useful for
bootstrapping a fresh machine or recovering after a local DB reset.

With --project, pulls one project from the start. For your own project
(NAME) the facts land under that project tag. For a project shared
with you by another user (OWNER/NAME, e.g. alice/notes) the pull is a
full re-sweep of that project: its facts are mirrored under
OWNER/NAME — ` + "`shmem ask --project alice/notes`" + ` reads them — and
retractions its owner has made are applied. The default pull already
does this incrementally, so --project is only needed to force a
complete re-sync of one shared project.

The remote argument is optional; defaults to the configured default.

  shmem pull                          # your new facts + shared projects
  shmem pull origin --all             # full corpus pull of your own data
  shmem pull --project alice/notes    # re-sync one project shared with you
  shmem pull --timeout 5m             # raise the deadline for a big backlog

Pull pages through all available facts until the server reports
hasMore=false (or the timeout expires). Cursors advance after every
page, so a partial pull that times out can be resumed by re-running.
Idempotent — facts keep their ids and dedup_key, so re-runs don't
duplicate.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			remoteName := ""
			if len(args) == 1 {
				remoteName = args[0]
			}
			// A specific project is always pulled from the start; ids
			// and dedup_key keep re-pulls idempotent. A cross-user ref
			// goes through the shared-project sweep so its facts are
			// stored as replicas under the full ref.
			if project != "" {
				if _, _, cross := permissions.ParseProjectRef(project); cross {
					return runPullShared(remoteName, timeout, project)
				}
				return runPullAll(remoteName, timeout, project)
			}
			if all {
				return runPullAll(remoteName, timeout, "")
			}
			if history {
				if !cmd.Flags().Changed("timeout") {
					timeout = historyDownloadTimeout
				}
				return runHistoryDownload(remoteName, timeout)
			}
			if background {
				if !cmd.Flags().Changed("timeout") {
					timeout = backgroundPullTimeout
				}
				return runBackgroundPull(remoteName, timeout)
			}
			return runPullSinceCursor(remoteName, timeout)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Pull every remote fact (ignore sync cursor)")
	cmd.Flags().StringVar(&project, "project", "", "Pull one project from the start: your own (NAME) or one shared with you (OWNER/NAME)")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "Pull deadline (cursor still persists after each page if it expires)")
	// --background is the detached pull a prompt hook spawns: silent,
	// and a no-op when another sync is already running.
	cmd.Flags().BoolVar(&background, "background", false, "Quiet pull that skips if another sync is running (used by hooks)")
	_ = cmd.Flags().MarkHidden("background")
	// --history is the detached download of the account's older history
	// that login starts (see startHistoryDownload).
	cmd.Flags().BoolVar(&history, "history", false, "Download the account's history older than the first catch-up (used by login)")
	_ = cmd.Flags().MarkHidden("history")
	return cmd
}

// runPullSinceCursor is the same delta-pull the lazy pull-on-read
// hook performs; invoking it explicitly is useful when the user
// wants confirmation that the remote's state has been mirrored locally.
// PullThenRead pages internally until the server reports hasMore=false
// or the caller's context expires; cursor persistence is per-page so
// partial pulls are resumable.
func runPullSinceCursor(remoteName string, timeout time.Duration) error {
	_, err := pullSinceCursor(remoteName, timeout, true, nil)
	return err
}

// pullSinceCursor is runPullSinceCursor printing its per-page stats
// only when verbose, calling onImport with each fact it adds, and
// returning how many it added.
func pullSinceCursor(remoteName string, timeout time.Duration, verbose bool, onImport func(types.Fact)) (int, error) {
	printf := func(format string, a ...any) {
		if verbose {
			fmt.Printf(format, a...)
		}
	}
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return 0, fmt.Errorf("open local DB: %w", err)
	}
	defer memDB.Close()

	synced, closer := openHostedSyncFor(memDB, remoteName)
	if synced == nil {
		return 0, noRemoteError(remoteName)
	}
	defer closer()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Refresh the cached account identity while a session is open —
	// hooks use the cache to stamp owner_user at write time.
	_, _ = synced.RefreshAccount(ctx)

	// Without a connection the pull below finds nothing and reads as
	// up to date; say what happened instead.
	if derr := synced.Unreachable(); derr != nil {
		return 0, unreachableError(remoteURL(remoteName), derr)
	}

	totalImported := 0
	totalDeduped := 0
	totalFetched := 0
	pages := 0
	err = synced.PullThenRead(ctx, sync.PullOptions{
		Wait:     true,
		OnWait:   func() { printf("Waiting for another sync to finish...\n") },
		OnImport: onImport,
		OnPage: func(s sync.PullPageStats) {
			pages = s.Page
			totalFetched += s.Fetched
			totalImported += s.Imported
			totalDeduped += s.Deduped
			printf("  page %d: fetched=%d imported=%d deduped=%d cursor=%s\n",
				s.Page, s.Fetched, s.Imported, s.Deduped, s.Cursor.Format(time.RFC3339))
		},
	})
	if err != nil {
		// Even on partial failure, surface what landed — cursor was
		// persisted page-by-page so the imports are durable.
		if pages > 0 {
			printf("Partial pull before error: %d facts across %d pages, %d deduped.\n",
				totalImported, pages, totalDeduped)
		}
		if sync.IsRefusal(err) {
			return totalImported, remoteRefusedError(remoteName, err)
		}
		return totalImported, fmt.Errorf("pull: %w", err)
	}
	if pages == 0 {
		printf("Pulled: cursor already current.\n")
	} else {
		printf("Pulled: %d facts across %d pages (%d deduped).\n", totalImported, pages, totalDeduped)
	}
	if isDefaultRemote(remoteName) {
		rep, err := syncIgnoreRules(ctx, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: syncing your .shmemignore rules: %v\n", err)
		}
		printIgnoreMerge(rep)
	}
	if isDefaultRemote(remoteName) {
		runCollabSweep(memDB, synced) // PROTOTYPE (internal/collab)
	}
	// An older-history download that stopped picks up again here.
	resumeHistoryDownload(remoteName, false)
	return totalImported, nil
}

// isDefaultRemote reports whether remoteName ("" for the default) names
// the default remote, the one whose account the rule files sync with.
func isDefaultRemote(remoteName string) bool {
	if remoteName == "" {
		return true
	}
	r, ok := shareclient.Remote()
	return ok && r.Name == remoteName
}

// backgroundPullTimeout bounds a hook-spawned background pull. Long
// enough for a sweep over several shared projects on a slow route;
// cursors persist per page, so a pull cut short resumes next time.
const backgroundPullTimeout = 2 * time.Minute

// runBackgroundPull is `shmem pull --background`: the default pull and
// sweep with no output, skipped when another sync holds the lock.
// Errors are swallowed — nobody is watching a detached process, and
// the next read or prompt retries.
func runBackgroundPull(remoteName string, timeout time.Duration) error {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return nil
	}
	defer memDB.Close()
	synced, closer := openHostedSyncFor(memDB, remoteName)
	if synced == nil {
		return nil
	}
	defer closer()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_ = synced.PullThenRead(ctx)
	if isDefaultRemote(remoteName) {
		_, _ = syncIgnoreRules(ctx, false)
		// PROTOTYPE: deliver nudges and check new teammate facts for
		// conflicts (internal/collab).
		runCollabSweep(memDB, synced)
	}
	resumeHistoryDownload(remoteName, true)
	return nil
}

// runPullShared pulls a project named by an OWNER/NAME ref. When OWNER
// is another account, the project is foreign: it is swept from the
// start of its membership stream (sync.PullSharedProject), so pulled
// facts are stored as replicas placed under the full ref — the same
// shape the background sweep writes, which the owner's unshare and
// delete events can retract. A ref naming the caller's own account is
// the caller's own project and takes the plain project pull.
func runPullShared(remoteName string, timeout time.Duration, ref string) error {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open local DB: %w", err)
	}
	synced, closer := openHostedSyncFor(memDB, remoteName)
	if synced == nil {
		memDB.Close()
		return noRemoteError(remoteName)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := synced.Refused(); err != nil {
		closer()
		memDB.Close()
		return remoteRefusedError(remoteName, err)
	}
	account, _ := synced.RefreshAccount(ctx)
	if account == "" {
		account = synced.Account()
	}
	if !isForeignRef(ref, account) {
		closer()
		memDB.Close()
		return runPullAll(remoteName, timeout, ref)
	}
	defer memDB.Close()
	defer closer()

	fmt.Printf("Pulling shared project %q...\n", ref)
	start := time.Now()
	stats, err := synced.PullSharedProject(ctx, ref)
	if err != nil {
		if errors.Is(err, sync.ErrNoRemote) {
			return fmt.Errorf("pull %s: remote unreachable", ref)
		}
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	fmt.Printf("Done. memberships=%d inserted=%d retracted=%d duration=%s\n",
		stats.Memberships, stats.Inserted, stats.Retracted, time.Since(start).Round(time.Second))
	return nil
}

// isForeignRef reports whether an OWNER/NAME ref names another
// account's project. An unknown account (never learned, server too old
// to say) counts the ref as foreign: the caller spelled out an owner,
// and a foreign sweep of their own project only adds a redundant
// placement, while treating a foreign project as their own stores
// replicas under a bare name its owner can never retract.
func isForeignRef(ref, account string) bool {
	owner, name, cross := permissions.ParseProjectRef(ref)
	if !cross || owner == "" || name == "" {
		return false
	}
	return owner != account
}

// runPullAll walks the remote with since=Unix(0,0), paging until
// has_more=false. Each fact is inserted locally; dedup_key prevents
// duplicates with already-present facts. Delete events in the walk
// delete the local copies they name (sync.ApplyDeleteEvents), the same
// as on an incremental pull, so --all is a backstop for deletes an
// incremental pull missed.
//
// Local facts the walk does not return are left alone. Missing from a
// complete walk does not prove a fact was deleted on the server: facts
// stored by an earlier --all carry no pulled-copy marker, so they look
// exactly like facts written here and not pushed yet, and marked
// copies may have come from a remote configured before this one.
//
// project scopes the sweep: "" pulls the caller's own data (all
// projects); a non-empty value pulls that one of the caller's own
// projects, and the facts land under its tag. A project shared by
// another user never comes through here (see runPullShared): the
// server tags those facts with the bare NAME, which would place the
// replicas in a local project of that name.
func runPullAll(remoteName string, timeout time.Duration, project string) error {
	store, err := remotes.Load()
	if err != nil {
		return fmt.Errorf("load remotes: %w", err)
	}
	r, ok := store.Get(remoteName)
	if !ok {
		return noRemoteError(remoteName)
	}

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open local DB: %w", err)
	}
	defer memDB.Close()

	connCtx, connCancel := context.WithTimeout(context.Background(), 10*time.Second)
	conn, cerr := remotedb.New(connCtx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	connCancel()
	if cerr != nil {
		if sync.IsRefusal(cerr) {
			return remoteRefusedError(remoteName, cerr)
		}
		if login.IsUnreachable(cerr) {
			return unreachableError(r.URL, cerr)
		}
		return fmt.Errorf("connect to remote: %w", cerr)
	}
	defer conn.Close()

	// Overall deadline for the whole sweep; per-page deadlines are
	// derived from this so a single slow page can't burn the budget.
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), timeout)
	defer deadlineCancel()

	// Delete events in the walk carry deletes made on other machines;
	// applying them needs this machine's pending queue (to withdraw a
	// deleted fact's push) and the account the remote authenticates as
	// (the events must be attributed to it). Without a queue (no shmem
	// root) the events are still skipped, never stored.
	synced, closeSynced := sync.OpenHostedQueue(memDB, remoteName)
	defer closeSynced()
	account := ""
	if synced != nil {
		actx, acancel := context.WithTimeout(deadlineCtx, 10*time.Second)
		named, aerr := conn.Account(actx)
		acancel()
		var ok bool
		if account, ok = sync.DeleteEventAccount(named, aerr, synced.Account()); !ok {
			// Unchecked events could come from anyone who writes to
			// the root; leave them for a later pull.
			warn.Warnf("sync", "could not confirm which account this is (%v); deletes made on other machines are not applied this time", aerr)
			synced = nil // closed by the deferred closeSynced
		}
	}

	// A scoped machine takes only the projects on its list.
	local := scope.LoadLocal()
	if local.Unusable() {
		return fmt.Errorf("shmem is in scoped mode and its project list can't be used, so nothing is downloaded. See: shmem admin scope")
	}
	if project != "" && local.Unlisted(project) {
		return fmt.Errorf("%q isn't one of the projects this machine captures (scoped mode), so it isn't downloaded. To add it: run shmem init in its folder", project)
	}
	if project != "" {
		fmt.Printf("Pulling project %q from %s...\n", project, remoteLabel(r))
	} else {
		fmt.Printf("Pulling everything from %s...\n", remoteLabel(r))
	}
	// Page by the server's arrival order; a server that predates it
	// pages by fact timestamp.
	cursor := time.Unix(0, 0)
	var seq int64
	byArrival := true
	const pageSize = 500
	totalFetched := 0
	totalInserted := 0
	totalDeduped := 0
	totalDeleted := 0
	unlisted := 0
	start := time.Now()

	for {
		// Per-page deadline: 60s OR remaining overall budget, whichever
		// is smaller. Caller's --timeout still caps the total.
		perPage := 60 * time.Second
		if d, ok := deadlineCtx.Deadline(); ok {
			if remain := time.Until(d); remain < perPage {
				perPage = remain
			}
		}
		pctx, pcancel := context.WithTimeout(deadlineCtx, perPage)
		var (
			facts   []types.Fact
			hasMore bool
			ferr    error
		)
		if byArrival {
			facts, seq, _, hasMore, ferr = conn.ListFactsArrivedAfter(pctx, seq, time.Time{}, pageSize, project)
			if errors.Is(ferr, remotedb.ErrNoArrivalCursor) {
				byArrival = false
			}
		}
		if !byArrival {
			facts, hasMore, ferr = conn.ListFactsSince(pctx, cursor, pageSize, project)
		}
		pcancel()
		if ferr != nil {
			return fmt.Errorf("list_facts_since: %w", ferr)
		}
		totalFetched += len(facts)

		for _, f := range facts {
			// Advance the cursor for EVERY fact seen, before any skip:
			// when a whole page dedups (re-pulling a project already
			// held locally), a cursor that only advances on insert
			// re-fetches page 1 forever.
			if f.Timestamp.After(cursor) {
				cursor = f.Timestamp
			}
			// Applied below, never stored: bookkeeping, not memory.
			if sync.IsOwnRootEvent(f) {
				continue
			}
			if local.Unlisted(f.Project) {
				if project == "" {
					unlisted++
					continue
				}
				// The server found this fact in the project asked
				// for, which is on the list, though the project it was
				// first saved in isn't: it belongs here, in that one.
				f.Project = project
			}
			// A fact id already present is the same fact (replication
			// preserves ids) — skip before the dedup-key check, which
			// misses facts stored before the dedup_key column existed.
			if f.ID != "" {
				if existing, err := memDB.Store.Get(f.ID); err == nil && existing != nil {
					totalDeduped++
					continue
				}
			}
			if f.DedupKey == "" {
				f.DedupKey = sync.ComputeDedupKey(f.Content, f.CallerUser, f.Timestamp)
			}
			// Skip if already locally present.
			if existing, err := memDB.Store.FindByDedupKey(f.DedupKey); err == nil && existing != nil {
				totalDeduped++
				continue
			}
			if _, err := memDB.InsertFact(f); err != nil {
				// The server enforces the same size cap on write, so an
				// oversized remote fact should only exist if it predates
				// the cap. Skip it rather than abort the whole sweep.
				if errors.Is(err, types.ErrFactTooLarge) {
					warn.Warnf("sync", "skipped oversized remote fact id=%s during pull: %v", f.ID, err)
					continue
				}
				return fmt.Errorf("insert fact id=%s: %w", f.ID, err)
			}
			totalInserted++
		}
		if synced != nil {
			n, derr := synced.ApplyDeleteEvents(account, facts)
			totalDeleted += n
			if derr != nil {
				warn.Warnf("sync", "a fact deleted on another machine is still here: %v", derr)
			}
		}

		fmt.Printf("  fetched=%d inserted=%d deduped=%d deleted=%d (cursor=%s)\n",
			totalFetched, totalInserted, totalDeduped, totalDeleted, cursor.Format(time.RFC3339))

		if !hasMore || len(facts) == 0 {
			break
		}
	}

	elapsed := time.Since(start).Round(time.Second)
	fmt.Println()
	fmt.Printf("Done. fetched=%d inserted=%d deduped=%d deleted=%d duration=%s\n",
		totalFetched, totalInserted, totalDeduped, totalDeleted, elapsed)
	if unlisted > 0 {
		fmt.Printf("Left on the account: %d facts in projects this machine doesn't capture. To add a project, run shmem init in its folder.\n", unlisted)
	}
	return nil
}
