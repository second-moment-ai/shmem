package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
	factstore "github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// `shmem push` is the manual force-sync verb. Two modes:
//
//   default:  drain the pending-write queue to the remote
//             (normally near-empty since writes auto-push; useful
//             after a long offline period or when debugging).
//   --all:    push every fact this root wrote to the remote, with dedup_key
//             so re-runs are idempotent. This is the "I just added
//             a remote, upload everything I have" operation.

func newPushCmd() *cobra.Command {
	var all bool
	var only []string
	var stranded bool
	var yes bool
	var batchSize int
	var workers int
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:   "push [remote]",
		Short: "Force-sync local writes to a remote shmem server",
		Long: `Manually push local writes to a remote. With no flags, drains
the pending-write queue (writes that haven't yet made it to the
remote, usually because the client was offline). With --all, uploads
every fact this machine wrote — useful right after running
` + "`shmem login`" + ` on a machine that already has data, or to
recover writes that never reached the queue. Replicas (facts pulled or
shared in) and other users' facts are left out.

The remote argument is optional; defaults to the configured default.

  shmem push                    # drain queue to default remote
  shmem push origin             # drain queue to "origin"
  shmem push --stranded         # list own facts that never queued, confirm, push
  shmem push --stranded --yes   # the same without the prompt (scripts)
  shmem push --all              # full upload to default remote
  shmem push --all --project x  # only project x's facts (repeatable)
  shmem push --all --workers 8  # parallelize the full upload
  shmem push --timeout 5m       # raise the deadline for a slow link

Both modes are idempotent: re-running after a crash or timeout picks
up where the previous run left off (server dedups by dedup_key).
Local DB is never modified — push is purely additive on the remote.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			remoteName := ""
			if len(args) == 1 {
				remoteName = args[0]
			}
			if len(only) > 0 && !all {
				return fmt.Errorf("--project goes with --all")
			}
			if all {
				return runPushAll(remoteName, batchSize, workers, only)
			}
			return runPushQueue(remoteName, timeout, strandedMode{on: stranded, yes: yes})
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Push every fact this machine wrote (not just the pending queue); replicas are left out")
	cmd.Flags().BoolVar(&stranded, "stranded", false, "List this machine's own facts that never entered the push queue (never replicas or other users' facts), confirm, then queue and drain them")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "With --stranded, push without asking")
	cmd.Flags().StringArrayVar(&only, "project", nil, "With --all, push only the facts in this project (repeatable)")
	cmd.Flags().IntVar(&batchSize, "batch", 100, "Most facts per server request; large facts go in smaller batches (only used with --all)")
	cmd.Flags().IntVar(&workers, "workers", 4, "Concurrent batch workers (only used with --all)")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "Drain deadline (each successful send commits immediately so partial progress survives)")
	cmd.MarkFlagsMutuallyExclusive("all", "stranded")
	return cmd
}

// runPushQueue drains the pending-write queue via the sync orchestrator.
// Each successful send deletes its row from the queue immediately, so
// hitting the timeout mid-drain leaves the rest queued and re-running
// continues from there.
//
// Exit semantics (v0.2.4): distinguishes clean-partial-drain (deadline
// hit, 0 failures, some skipped) from hard failure (any failed delivery
// or non-deadline error). Pre-v0.2.4 the deadline-hit case returned
// ctx.Err nonzero even when failed=0, which a bug report called
// out as confusing: "Pushed: sent=283 failed=0 skipped=757; Error:
// context deadline exceeded" looks alarming but is expected partial
// progress that re-running drains. Now: failed=0 + deadline → exit 0
// with a clear "re-run to drain remaining" message.
//
// With stranded.on it first lists the machine's own facts that never
// entered the queue (sync.Unpushed, after refreshing the account they
// are matched against) and, once confirmed, queues them.
func runPushQueue(remoteName string, timeout time.Duration, stranded strandedMode) error {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open local DB: %w", err)
	}
	defer memDB.Close()

	synced, closer := openHostedSyncFor(memDB, remoteName)
	if synced == nil {
		return noRemoteError(remoteName)
	}
	defer closer()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Inline progress under -v: print every 25 sends (and the first one,
	// so users see something quickly on slow links). Throttled so we
	// don't spam stderr on small drains.
	var opts []pending.DrainOptions
	if globalFlags.Verbose {
		lastPrint := 0
		opts = append(opts, pending.DrainOptions{
			OnProgress: func(p pending.DrainProgress) {
				processed := p.Sent + p.Failed
				if processed-lastPrint >= 25 || processed == 1 || processed == p.Total {
					fmt.Fprintf(os.Stderr, "  [%d/%d] sent=%d failed=%d\n",
						processed, p.Total, p.Sent, p.Failed)
					lastPrint = processed
				}
			},
		})
	}

	// Refresh the cached account identity while a session is open —
	// hooks use the cache to stamp owner_user at write time.
	_, _ = synced.RefreshAccount(ctx)

	if stranded.on {
		facts, unreadable, uerr := synced.Unpushed(os.Getenv("SHMEM_CALLER_USER"))
		if uerr != nil {
			return uerr
		}
		warnUnreadable(unreadable)
		if len(facts) > 0 {
			if !confirmStranded(facts, stranded.yes) {
				return nil
			}
			n, qerr := synced.QueueFacts(facts)
			if qerr != nil {
				return qerr
			}
			fmt.Printf("Queued %d fact(s) that had never been pushed.\n", n)
		} else {
			fmt.Println("No stranded facts: every fact this machine wrote has been queued.")
		}
	}

	// Without a connection the drain below sends nothing and reads as
	// clean; say what happened instead. Stranded facts are queued
	// above first, since queuing needs no server.
	if derr := synced.Unreachable(); derr != nil {
		uerr := unreachableError(remoteURL(remoteName), derr)
		if n, qerr := synced.Queued(); qerr == nil && n > 0 {
			return fmt.Errorf("%w (%s still queued here)", uerr, loginflow.Count(n, "memory", "memories"))
		}
		return uerr
	}

	res, err := synced.FlushPending(ctx, opts...)
	if sync.IsRefusal(err) {
		return remoteRefusedError(remoteName, err)
	}
	if res.Busy {
		fmt.Println("Another push is draining the queue right now; it sends everything queued.")
		return nil
	}

	// Clean partial drain: deadline hit, no failed sends, just didn't
	// finish before the budget. errors.Is unwraps the wrapped DeadlineExceeded.
	if err != nil && res.Failed == 0 && errors.Is(err, context.DeadlineExceeded) {
		if res.Skipped > 0 {
			fmt.Printf("Pushed: %d sent, %d skipped (deadline reached — re-run to drain remaining)\n",
				res.Sent, res.Skipped)
		} else {
			fmt.Printf("Pushed: %d sent.\n", res.Sent)
		}
		return nil
	}

	if res.Dropped > 0 {
		fmt.Printf("Pushed: sent=%d failed=%d skipped=%d dropped=%d\n", res.Sent, res.Failed, res.Skipped, res.Dropped)
	} else {
		fmt.Printf("Pushed: sent=%d failed=%d skipped=%d\n", res.Sent, res.Failed, res.Skipped)
	}
	if res.Failed > 0 {
		fmt.Fprintf(os.Stderr, "  %d facts failed delivery — inspect with `shmem admin queue --tail-log`\n", res.Failed)
	}
	return err
}

// drainQueue sends what this machine queued for the named remote, such
// as memory saved while it was signed out, quietly. It returns how many
// memories it sent.
func drainQueue(remoteName string, timeout time.Duration) (int, error) {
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
	_, _ = synced.RefreshAccount(ctx)
	res, err := synced.FlushPending(ctx)
	return res.Sent, err
}

// strandedMode is `push --stranded [--yes]`.
type strandedMode struct{ on, yes bool }

// Prompt plumbing for --stranded; tests swap them.
var (
	strandedIn          io.Reader = os.Stdin
	strandedInteractive           = isInteractive
)

// confirmStranded lists the facts --stranded would push and asks
// before pushing them. yes skips the question; without a terminal to
// ask on, it lists and declines.
func confirmStranded(facts []types.Fact, yes bool) bool {
	fmt.Printf("%d fact(s) written here never entered the push queue:\n", len(facts))
	for _, f := range facts {
		id := string(f.ID)
		if len(id) > 8 {
			id = id[:8]
		}
		fmt.Printf("  %s  %s  %s\n", id, f.Timestamp.Local().Format("2006-01-02 15:04"), snippet(f.Content, 60))
	}
	fmt.Println("Any the server already holds (an earlier full push) are folded there, not duplicated.")
	if yes {
		return true
	}
	if !strandedInteractive() {
		fmt.Println("Not pushed: no terminal to confirm on. Re-run with --yes to push them.")
		return false
	}
	fmt.Printf("Push these %d fact(s)? [y/N] ", len(facts))
	line, _ := bufio.NewReader(strandedIn).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		fmt.Println("Not pushed.")
		return false
	}
	return true
}

// snippet is content's first n runes on one line.
func snippet(content string, n int) string {
	one := strings.Join(strings.Fields(content), " ")
	if r := []rune(one); len(r) > n {
		return string(r[:n]) + "…"
	}
	return one
}

// runPushAll is the bulk-upload path: load every fact from the
// local SQLite, compute dedup_keys, chunk, and dispatch to N
// workers each holding their own MCP session. The per-worker
// session sidesteps SDK-internal CallTool serialization; on a 14k
// corpus four workers cut the upload from ~30 minutes to ~90 seconds.
// With projects, only those projects' facts go.
func runPushAll(remoteName string, batchSize, workers int, projects []string) error {
	_, err := pushAll(remoteName, batchSize, workers, pushAllOutput{verbose: true, projects: projects})
	return err
}

// pushAllOutput says what a full push prints. verbose is `shmem push
// --all`'s stats; otherwise nothing, and progress, when set, hears how
// far along it is. projects, when set, limits the push to the facts
// whose primary project (the one they are sent under) is listed.
type pushAllOutput struct {
	verbose  bool
	progress func(done, total int)
	projects []string
}

// pushAllStats is what a full push did.
type pushAllStats struct {
	Total int // own facts it tried to upload
	// Memories is how many of Total are memories; the rest are share
	// events.
	Memories int
	Stored   int // newly stored on the server
	Deduped  int // the server already had
	Skipped  int
	Failed   int
	// Of Stored and Deduped, the memories: share events ride along in
	// a full upload but are bookkeeping, so reports count these.
	StoredMemories  int
	DedupedMemories int
	// Unreadable is how many local facts were left out because their
	// stored timestamp can't be parsed.
	Unreadable int
}

// warnUnreadable says how many local facts an upload left out because
// their stored timestamp can't be parsed.
func warnUnreadable(n int) {
	if n > 0 {
		fmt.Fprintf(os.Stderr, "warning: skipped %s with an unreadable timestamp; the rest are uploaded\n",
			loginflow.Count(n, "local fact", "local facts"))
	}
}

// pushBatchBytes is the most encoded fact data one full-upload request
// carries, whatever --batch says: the server refuses a larger body (see
// remotedb.MaxBatchBytes). Tests change it.
var pushBatchBytes = remotedb.MaxBatchBytes

// pushErrorsShown is how many distinct batch errors a full upload prints.
const pushErrorsShown = 5

// cutBatches splits facts into consecutive batches of at most count
// facts and at most maxBytes of encoded data. A fact larger than
// maxBytes on its own still gets a batch, alone.
func cutBatches(facts []types.Fact, count, maxBytes int) [][]types.Fact {
	var out [][]types.Fact
	start, size := 0, 0
	for i := range facts {
		n := remotedb.BatchFactSize(facts[i])
		if i > start && (i-start >= count || size+n > maxBytes) {
			out = append(out, facts[start:i])
			start, size = i, 0
		}
		size += n
	}
	if start < len(facts) {
		out = append(out, facts[start:])
	}
	return out
}

// pushErrors collects the batch failures of a full upload: the first
// few distinct ones, in the order they happened.
type pushErrors struct {
	mu    stdsync.Mutex
	seen  map[string]bool
	first string
}

// add records err and reports whether it is one of the first few
// distinct errors, the ones worth printing.
func (p *pushErrors) add(err error) bool {
	msg := err.Error()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen[msg] || len(p.seen) >= pushErrorsShown {
		return false
	}
	if p.seen == nil {
		p.seen = map[string]bool{}
		p.first = msg
	}
	p.seen[msg] = true
	return true
}

func (p *pushErrors) firstCause() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.first
}

func pushAll(remoteName string, batchSize, workers int, out pushAllOutput) (pushAllStats, error) {
	var st pushAllStats
	printf := func(format string, a ...any) {
		if out.verbose {
			fmt.Printf(format, a...)
		}
	}
	if batchSize < 1 {
		batchSize = 1
	}
	if workers < 1 {
		workers = 1
	}

	store, err := remotes.Load()
	if err != nil {
		return st, fmt.Errorf("load remotes: %w", err)
	}
	r, ok := store.Get(remoteName)
	if !ok {
		return st, noRemoteError(remoteName)
	}

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return st, fmt.Errorf("open local DB: %w", err)
	}
	defer memDB.Close()

	facts, unreadable, err := memDB.Store.AllReadable()
	if err != nil {
		return st, fmt.Errorf("read local facts: %w", err)
	}
	st.Unreadable = unreadable
	if out.verbose {
		warnUnreadable(unreadable)
	}
	// Only facts this root wrote: a replica uploaded here would be
	// filed under the pusher's account. Share events are left out too,
	// as the push queue leaves them out. Refresh the account first, as
	// the queue drain does, so ownership is judged against it.
	account := sync.CachedAccount(remoteName)
	if synced, closer := openHostedSyncFor(memDB, remoteName); synced != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if a, _ := synced.RefreshAccount(ctx); a != "" {
			account = a
		}
		cancel()
		closer()
	}
	stamp := os.Getenv("SHMEM_CALLER_USER")
	// Memories first, then share events, so no batch mixes the two and
	// the per-batch counts say how many memories were stored. Both keep
	// to the chosen projects. A local-only project (projects.SetLocalOnly)
	// stays on this machine unless it is named.
	localOnly := scope.LoadLocal()
	var own, events []types.Fact
	otherProjects, localOnlyLeft, unlistedLeft := 0, 0, 0
	for _, f := range facts {
		if !sync.FullUploadFact(f, account, stamp) {
			continue
		}
		project := loginflow.ProjectLabel(f.Project)
		// On a scoped machine a project that isn't on the list stays
		// here even when named: the list is what says it may sync.
		if localOnly.Unlisted(project) {
			unlistedLeft++
			continue
		}
		if len(out.projects) > 0 && !containsString(out.projects, project) {
			otherProjects++
			continue
		}
		if len(out.projects) == 0 && localOnly.Has(project) {
			localOnlyLeft++
			continue
		}
		if f.Metadata["kind"] == "share-event" {
			events = append(events, f)
		} else {
			own = append(own, f)
		}
	}
	notOwn := len(facts) - len(own) - len(events) - otherProjects - localOnlyLeft - unlistedLeft
	memories := len(own)
	st.Memories = memories
	facts = append(own, events...)
	total := len(facts)

	st.Total = total

	printf("Local facts: %d", total)
	if notOwn > 0 {
		printf(" (%d replicas, share events and other users' facts left out)", notOwn)
	}
	printf("\n")
	if len(out.projects) > 0 {
		printf("Projects:    %s (%d facts in other projects left out)\n", strings.Join(out.projects, ", "), otherProjects)
	}
	if localOnlyLeft > 0 {
		printf("Local-only:  %d facts in %s left out (name one with --project to push it)\n", localOnlyLeft, strings.Join(projects.LocalOnlyProjects(), ", "))
	}
	if unlistedLeft > 0 {
		printf("Not added:   %d facts left out, in projects this machine doesn't capture (scoped mode; shmem init in a project's folder adds it)\n", unlistedLeft)
	}
	printf("Remote:      %s\n", remoteLabel(r))
	printf("Workers:     %d × batch %d (at most %d MiB each)\n", workers, batchSize, pushBatchBytes>>20)
	printf("\n")

	if total == 0 {
		printf("Nothing to push.\n")
		return st, nil
	}

	// One MCP session per worker. Independent sessions sidestep any
	// SDK-internal serialization across CallTool calls.
	connect := func() (*remotedb.RemoteMemoryDB, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	}
	rs := make([]*remotedb.RemoteMemoryDB, workers)
	for i := 0; i < workers; i++ {
		conn, cerr := connect()
		if cerr != nil {
			for j := 0; j < i; j++ {
				_ = rs[j].Close()
			}
			if sync.IsRefusal(cerr) {
				return st, remoteRefusedError(remoteName, cerr)
			}
			if login.IsUnreachable(cerr) {
				return st, unreachableError(r.URL, cerr)
			}
			return st, fmt.Errorf("connect to remote (worker %d): %w", i, cerr)
		}
		rs[i] = conn
	}
	defer func() {
		for _, conn := range rs {
			_ = conn.Close()
		}
	}()

	// Compute dedup_keys + chunk into batches before dispatching.
	// Doing this once up front keeps the worker hot path simple.
	for i := range facts {
		if facts[i].DedupKey == "" {
			facts[i].DedupKey = sync.ComputeDedupKey(facts[i].Content, facts[i].CallerUser, facts[i].Timestamp)
		}
		// The server files each fact under the account; the device
		// stamp rides along as provenance, as a queued push sends it,
		// so other machines can say which machine wrote it.
		if f := &facts[i]; f.CallerUser != "" && f.CallerUser != account && f.Metadata[factstore.AuthorStampKey] == "" {
			m := make(map[string]string, len(f.Metadata)+1)
			for k, v := range f.Metadata {
				m[k] = v
			}
			m[factstore.AuthorStampKey] = f.CallerUser
			f.Metadata = m
		}
	}
	type job struct {
		idx      int
		batch    []types.Fact
		memories bool
	}
	var batches []job
	// The first part is the memories, the second the share events; a
	// batch counts as memories by its part, not its offset (with no
	// memories, the share events start at 0 too).
	for p, part := range [][2]int{{0, memories}, {memories, total}} {
		for _, b := range cutBatches(facts[part[0]:part[1]], batchSize, pushBatchBytes) {
			batches = append(batches, job{idx: len(batches), batch: b, memories: p == 0})
		}
	}

	jobs := make(chan job, workers*2)
	var stored, deduped, skipped, failedFacts atomic.Int64
	var failures pushErrors
	var storedMem, dedupedMem atomic.Int64
	var wg stdsync.WaitGroup
	start := time.Now()

	progStop := make(chan struct{})
	progDone := make(chan struct{})
	go func() {
		defer close(progDone)
		every := 2 * time.Second
		if out.progress != nil {
			every = 250 * time.Millisecond
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-progStop:
				return
			case <-t.C:
				processed := stored.Load() + deduped.Load() + skipped.Load() + failedFacts.Load()
				if out.progress != nil {
					out.progress(int(processed), total)
				}
				if !out.verbose {
					continue
				}
				elapsed := time.Since(start).Round(time.Second)
				pct := int(processed) * 100 / total
				fmt.Printf("  [%3d%%] %d/%d facts (stored=%d deduped=%d skipped=%d failed=%d, %s elapsed)\n",
					pct, processed, total, stored.Load(), deduped.Load(), skipped.Load(), failedFacts.Load(), elapsed)
			}
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			// send uploads one batch on this worker's session. A failed
			// call can leave the session closed (a refused request body
			// does), which would fail every later batch too, so the
			// session is dropped and the next send opens a new one.
			send := func(batch []types.Fact) (remotedb.BatchInsertResult, error) {
				if rs[workerID] == nil {
					conn, cerr := connect()
					if cerr != nil {
						return remotedb.BatchInsertResult{}, fmt.Errorf("reconnect to remote: %w", cerr)
					}
					rs[workerID] = conn
				}
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				res, ierr := rs[workerID].BatchInsert(ctx, batch)
				if ierr != nil {
					_ = rs[workerID].Close()
					rs[workerID] = nil
				}
				return res, ierr
			}
			// upload sends a batch, halving it for as long as the server
			// refuses it as too large: the byte budget is an estimate,
			// and a server or proxy may accept less than it assumes.
			var upload func(j job, batch []types.Fact)
			upload = func(j job, batch []types.Fact) {
				res, ierr := send(batch)
				if ierr != nil && errors.Is(ierr, remotedb.ErrRequestTooLarge) && len(batch) > 1 {
					half := len(batch) / 2
					upload(j, batch[:half])
					upload(j, batch[half:])
					return
				}
				if ierr != nil {
					failedFacts.Add(int64(len(batch)))
					if failures.add(ierr) && out.verbose {
						fmt.Fprintf(os.Stderr, "  batch %d failed (%d facts): %v\n", j.idx, len(batch), ierr)
					}
					return
				}
				stored.Add(int64(res.Stored))
				deduped.Add(int64(res.Deduped))
				if j.memories {
					storedMem.Add(int64(res.Stored))
					dedupedMem.Add(int64(res.Deduped))
				}
				skipped.Add(int64(res.Skipped))
				failedFacts.Add(int64(res.Failed))
			}
			for j := range jobs {
				upload(j, j.batch)
			}
		}(w)
	}

	for _, j := range batches {
		jobs <- j
	}
	close(jobs)
	wg.Wait()
	// Signal the progress goroutine to exit (via progStop) and wait for it
	// (via progDone) so output is flushed before returning. Earlier code
	// called close(progDone) here AND in the goroutine's defer, which
	// raced and panicked under CI with "close of closed channel".
	close(progStop)
	<-progDone

	st.Stored, st.Deduped = int(stored.Load()), int(deduped.Load())
	st.Skipped, st.Failed = int(skipped.Load()), int(failedFacts.Load())
	st.StoredMemories, st.DedupedMemories = int(storedMem.Load()), int(dedupedMem.Load())
	if out.progress != nil {
		out.progress(st.Stored+st.Deduped+st.Skipped+st.Failed, total)
	}
	elapsed := time.Since(start).Round(time.Second)
	printf("\n")
	printf("Done. stored=%d deduped=%d skipped=%d failed=%d duration=%s\n",
		st.Stored, st.Deduped, st.Skipped, st.Failed, elapsed)
	if st.Failed > 0 {
		if cause := failures.firstCause(); cause != "" {
			return st, fmt.Errorf("%d facts failed to upload (first error: %s) — re-run to retry (idempotent)", st.Failed, cause)
		}
		return st, fmt.Errorf("%d facts failed to upload — re-run to retry (idempotent)", st.Failed)
	}
	return st, nil
}

// noRemoteError is the standard error when push/pull can't find a
// remote — covers the "no default configured" and "named remote
// doesn't exist" cases with one message that always tells the user
// how to fix it.
func noRemoteError(remoteName string) error {
	if remoteName != "" {
		return fmt.Errorf("remote %q not found — list configured remotes with `shmem remote list`", remoteName)
	}
	return errors.New("this machine isn't signed in to a shmem server. To sign in: shmem login")
}
