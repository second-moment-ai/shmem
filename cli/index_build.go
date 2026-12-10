package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
)

// The one-time build: a store written before the ranking index or
// session tracking existed has its old facts to index (see
// store.BuildRankIndex). The background does it on its own, in the
// build's large batches: a write that leaves old facts starts a detached
// drain that runs the build, and long-running processes run it in place.
// `shmem admin index-build` runs it in the foreground, for a user who
// wants it done now; install and upgrade start it in the background. A
// user who answers --never keeps the old facts out of the background.
// Earlier versions could defer the build and schedule it for the night
// (see index_build_schedule.go); a job they installed still runs once and
// removes itself.

// indexBuildForegroundLimit is the longest estimate built in the
// foreground without a terminal, where nobody chose to wait: a longer
// build is started in the background instead.
const indexBuildForegroundLimit = time.Minute

// indexBuildCmd is how the user runs the build; printed in hints.
const indexBuildCmd = "shmem admin index-build"

func newIndexBuildCmd() *cobra.Command {
	var yes, quiet, never, scheduled bool
	cmd := &cobra.Command{
		Use:   "index-build",
		Short: "Run the one-time index build for facts stored before this version, now",
		Long: `Builds, for facts stored before this version, the indexes newer versions
keep as facts arrive: session tracking (which facts belong to which agent
session) and the ranking index (each fact's identifiers and word counts,
which ask's reranker and identifier links read).

You don't need to run it: shmem builds them in the background on its own,
starting with the first write after an upgrade, and install and upgrade
start it too. Run this to have it done now, in the foreground, with a
progress line: about 2 to 3 minutes per million facts. Without a
terminal, a build estimated at a minute or more is started in the
background instead (--yes builds in the foreground anyway).

--never keeps the old facts out of the background ranking build for
good: new facts are still indexed as they arrive, and ask ranks with what
is indexed. Running this command without it still builds, and ends that.
With SHMEM_QA_RERANK and SHMEM_QA_IDENT_LINKS both off, nothing reads the
ranking index, and the background leaves the old facts the same way.
Neither holds back session tracking, which the background still finishes.

While it runs, agents' hooks may be slow to save memories. Stopping it
(Ctrl-C) keeps what it did; the background does the rest.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if scheduled {
				return runScheduledIndexBuild(cmd.OutOrStdout(), projects.GetActiveDBPath())
			}
			if never {
				return neverIndexBuild(cmd.OutOrStdout(), projects.GetActiveDBPath())
			}
			return runIndexBuild(cmd.OutOrStdout(), projects.GetActiveDBPath(), indexBuildOpts{yes: yes, auto: quiet})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Build in the foreground even without a terminal")
	cmd.Flags().BoolVar(&never, "never", false, "Keep the old facts out of the background ranking build (session tracking still finishes)")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "Run as install and upgrade do: start the build in the background, quiet with nothing to build")
	_ = cmd.Flags().MarkHidden("quiet")
	cmd.Flags().BoolVar(&scheduled, "scheduled", false, "Run as a nightly job installed by an earlier version does")
	_ = cmd.Flags().MarkHidden("scheduled")
	cmd.MarkFlagsMutuallyExclusive("yes", "never")
	return cmd
}

type indexBuildOpts struct {
	yes      bool // build in the foreground whatever the estimate
	noPrompt bool // no terminal to show progress on (install --yes)
	// auto: run by install or upgrade, not asked for. It starts the build
	// in the background, prints nothing when there is nothing to build,
	// and starts no build the user turned off.
	auto   bool
	indent string
}

// indexBuildAction is what the command does with an estimate.
type indexBuildAction int

const (
	indexBuildNothing indexBuildAction = iota
	indexBuildNow
	indexBuildBackground
)

// decideIndexBuild picks the action for an estimate: nothing to build;
// build now when asked to, on a terminal, or when it is short (under a
// minute); otherwise start it in the background.
func decideIndexBuild(est store.UpgradeEstimate, yes, terminal bool) indexBuildAction {
	switch {
	case est.Empty():
		return indexBuildNothing
	case yes, terminal, est.Total() < indexBuildForegroundLimit:
		return indexBuildNow
	default:
		return indexBuildBackground
	}
}

// indexBuildTerminal reports whether the build runs on a terminal; a var
// so tests can say.
var indexBuildTerminal = isInteractive

// indexBuildEstimate is store.FactStore.EstimateUpgrade; a var so tests
// can make a build long.
var indexBuildEstimate = (*store.FactStore).EstimateUpgrade

// indexBuildSpawn starts the background build of a store's facts
// directory: the detached drain a write would start. A var so tests
// don't start a process.
var indexBuildSpawn = SpawnRankBackfill

// runIndexBuild estimates the store's build and builds it now, starts it
// in the background, or does nothing (see decideIndexBuild).
func runIndexBuild(w io.Writer, dbPath string, o indexBuildOpts) error {
	factsDir := filepath.Join(dbPath, "facts")
	if _, err := os.Stat(filepath.Join(factsDir, "shmem.db")); err != nil {
		if !o.auto {
			fmt.Fprintf(w, "%sNo memory store at %s yet; nothing to build.\n", o.indent, tildePath(dbPath))
		}
		return nil
	}
	// Run by another user (root, under sudo shmem upgrade or install),
	// the build would leave files in the store its owner cannot write.
	if owner, other := ownedByOther(filepath.Join(factsDir, "shmem.db")); other {
		fmt.Fprintf(w, "%s%s Index build skipped: the store belongs to %s, not the user running this. As that user, run: %s\n", o.indent, markNote(), owner, cyan(indexBuildCmd))
		return nil
	}
	st, err := store.Open(factsDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	if st.ReadOnly() {
		if !o.auto {
			fmt.Fprintf(w, "%sThe store is read-only; nothing to build.\n", o.indent)
		}
		return nil
	}
	est, err := indexBuildEstimate(st, false)
	if err != nil {
		return err
	}
	if est.Empty() {
		// A job an earlier version scheduled has nothing left to do.
		indexjob.Remove(dbPath)
		if !o.auto {
			fmt.Fprintf(w, "%sIndexes are up to date; nothing to build.\n", o.indent)
		}
		return nil
	}
	if o.auto {
		if why := indexBuildOffReason(st); why != "" {
			// A job scheduled before it was turned off doesn't see the
			// shell's settings, and would still build: remove it.
			indexjob.Remove(dbPath)
			if est.SessionFacts >= store.RankBuildMinBacklog {
				// Neither holds back session tracking: start it now
				// rather than at the next write.
				if abs, err := filepath.Abs(factsDir); err == nil {
					factsDir = abs
				}
				indexBuildSpawn(factsDir)
				if est.RankFacts > 0 {
					fmt.Fprintf(w, "%s%s Older facts not indexed for ranking (%s); session tracking for them finishes in the background. To index them for ranking too: %s\n", o.indent, markNote(), why, cyan(indexBuildCmd))
				} else {
					fmt.Fprintf(w, "%s%s Session tracking for older facts finishes in the background. To wait for it instead: %s\n", o.indent, markNote(), cyan(indexBuildCmd))
				}
				return nil
			}
			fmt.Fprintf(w, "%s%s Index build not started (%s). To build: %s\n", o.indent, markNote(), why, cyan(indexBuildCmd))
			return nil
		}
		return backgroundIndexBuild(w, factsDir, est, o.indent, "")
	}
	// Asked for: that ends a never, so the background finishes what this
	// run doesn't.
	if err := st.SetRankBuildNever(false); err != nil {
		return err
	}
	// Ctrl-C from here on stops the build, not the process.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	// Time one batch of each on this machine for the estimate; the
	// batches count as progress.
	if est.RankFacts >= store.RankBuildBatch {
		fmt.Fprintf(w, "%sTiming the one-time index build on this store...\n", o.indent)
	}
	if est, err = indexBuildEstimate(st, true); err != nil {
		return err
	}
	switch decideIndexBuild(est, o.yes, !o.noPrompt && indexBuildTerminal()) {
	case indexBuildNothing:
		// The timing batches were all there was.
		indexjob.Remove(dbPath)
		fmt.Fprintf(w, "%s%s Index build done.\n", o.indent, markOK())
		return nil
	case indexBuildBackground:
		return backgroundIndexBuild(w, factsDir, est, o.indent, "That is a minute or more, and there is no terminal, so it runs in the background.")
	}
	if ctx.Err() != nil {
		return backgroundIndexBuild(w, factsDir, est, o.indent, "Stopped.")
	}
	fmt.Fprintf(w, "%s%s\n", o.indent, describeIndexBuild(est))
	return buildIndexNow(ctx, w, st, dbPath, o)
}

// indexBuildOffReason says why install and upgrade don't start the
// build, "" when they do: the user answered never, or nothing reads the
// ranking index.
func indexBuildOffReason(st *store.FactStore) string {
	if never, err := st.RankBuildNever(); err == nil && never {
		return "you chose never"
	}
	if !qa.RankingIndexUsed() {
		return qa.RerankEnv + " and " + qa.IdentLinksEnv + " are off"
	}
	return ""
}

// backgroundIndexBuild starts the build in the background, after why, if
// given, and says so. It removes a job an earlier version installed for
// the store: the background build does that job's work, and the job
// might otherwise outlive it (see runScheduledIndexBuild).
func backgroundIndexBuild(w io.Writer, factsDir string, est store.UpgradeEstimate, indent, why string) error {
	if abs, err := filepath.Abs(factsDir); err == nil {
		factsDir = abs
	}
	indexBuildSpawn(factsDir)
	indexjob.Remove(filepath.Dir(factsDir))
	if why != "" {
		fmt.Fprintf(w, "%s%s\n", indent, why)
	}
	fmt.Fprintf(w, "%sIndexing %s facts from before this version in the background (%s); ask ranks with what is indexed so far meanwhile. To wait for it instead: %s\n",
		indent, groupDigits(max(est.RankFacts, est.SessionFacts)), aboutDuration(est.Total()), cyan(indexBuildCmd))
	return nil
}

// neverIndexBuild is --never: the background leaves the old facts.
func neverIndexBuild(w io.Writer, dbPath string) error {
	factsDir := filepath.Join(dbPath, "facts")
	if _, err := os.Stat(filepath.Join(factsDir, "shmem.db")); err != nil {
		fmt.Fprintf(w, "No memory store at %s yet; nothing to turn off.\n", tildePath(dbPath))
		return nil
	}
	st, err := store.Open(factsDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	if err := st.SetRankBuildNever(true); err != nil {
		return err
	}
	indexjob.Remove(dbPath)
	fmt.Fprintln(w, "Facts from before this version won't be indexed for ranking in the background; new facts still are, and ask ranks with what is indexed.")
	if left, err := st.SessionBackfillLeft(); err == nil && left > 0 {
		fmt.Fprintln(w, "Session tracking for them still finishes in the background.")
	}
	fmt.Fprintf(w, "To build it later: %s\n", cyan(indexBuildCmd))
	return nil
}

// describeIndexBuild says what the build has to do and how long it should
// take.
func describeIndexBuild(est store.UpgradeEstimate) string {
	var what []string
	if est.SessionFacts > 0 {
		what = append(what, fmt.Sprintf("%s facts to scan for session tracking", groupDigits(est.SessionFacts)))
	}
	if est.RankFacts > 0 {
		what = append(what, fmt.Sprintf("%s facts to index for ranking", groupDigits(est.RankFacts)))
	}
	return fmt.Sprintf("This store has a one-time index build left (%s): %s.",
		strings.Join(what, ", "), aboutDuration(est.Total()))
}

// hookWarning is the warning about captures during a build.
const hookWarning = "While it runs, agents' hooks may be slow to save memories."

// buildIndexNow runs the build with a progress line. Ctrl-C stops the
// build after its current batch, not the process, so install or upgrade
// goes on with its other steps; the background does the rest.
func buildIndexNow(ctx context.Context, w io.Writer, st *store.FactStore, dbPath string, o indexBuildOpts) error {
	fmt.Fprintf(w, "%sBuilding now. %s Ctrl-C stops it; the background does the rest.\n", o.indent, hookWarning)
	p := newBuildProgress(w, o.indent)
	start := time.Now()
	done, err := st.BuildRankIndex(ctx, p.report)
	p.finish()
	if err != nil {
		return fmt.Errorf("index build: %w (what it built is kept; run %s to resume)", err, indexBuildCmd)
	}
	if !done {
		est, err := indexBuildEstimate(st, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "%sStopped before the end; what it built is kept.\n", o.indent)
		return backgroundIndexBuild(w, filepath.Join(dbPath, "facts"), est, o.indent, "")
	}
	indexjob.Remove(dbPath)
	fmt.Fprintf(w, "%s%s Index build done in %s.\n", o.indent, markOK(), time.Since(start).Round(time.Second))
	return nil
}

// buildProgress prints the build's progress: one line rewritten in place
// on a terminal, otherwise a line every buildProgressEvery.
type buildProgress struct {
	w       io.Writer
	indent  string
	tty     bool
	last    time.Time
	stage   string
	started time.Time // when the current stage started
	pending bool      // a line is open on the terminal
}

const buildProgressEvery = 15 * time.Second

func newBuildProgress(w io.Writer, indent string) *buildProgress {
	tty := false
	if f, ok := w.(*os.File); ok {
		tty = isatty.IsTerminal(f.Fd())
	}
	return &buildProgress{w: w, indent: indent, tty: tty}
}

func (p *buildProgress) report(pr store.RankBuildProgress) {
	now := time.Now()
	if pr.Stage != p.stage {
		p.finish()
		p.stage, p.started = pr.Stage, now
	}
	line := progressLine(pr, now.Sub(p.started))
	if p.tty {
		fmt.Fprintf(p.w, "\r\x1b[K%s  %s", p.indent, line)
		p.pending = true
		return
	}
	if now.Sub(p.last) >= buildProgressEvery || pr.Left == 0 {
		fmt.Fprintf(p.w, "%s  %s\n", p.indent, line)
		p.last = now
	}
}

func (p *buildProgress) finish() {
	if p.pending {
		fmt.Fprintln(p.w)
		p.pending = false
	}
}

// progressLine is one progress line: the stage, the facts done of the
// total, and, from the rate so far in the stage, the time left.
func progressLine(pr store.RankBuildProgress, inStage time.Duration) string {
	name := "ranking index"
	if pr.Stage == "session" {
		name = "session tracking"
	}
	line := fmt.Sprintf("%s: %s of %s facts", name, groupDigits(pr.Done), groupDigits(pr.Done+pr.Left))
	if pr.Done > 0 && pr.Left > 0 && inStage > 0 {
		left := time.Duration(float64(inStage) / float64(pr.Done) * float64(pr.Left))
		line += ", " + strings.TrimPrefix(aboutDuration(left), "about ") + " left"
	}
	return line
}

// aboutDuration says roughly how long d is.
func aboutDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < 90*time.Second:
		return "about 1 minute"
	case d < 90*time.Minute:
		return fmt.Sprintf("about %d minutes", int(d.Round(time.Minute).Minutes()))
	default:
		return fmt.Sprintf("about %.1f hours", d.Hours())
	}
}

// groupDigits writes n with thousands separators.
func groupDigits(n int) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + groupDigits(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// postUpgradeIndexBuild runs the new binary's index build once an
// upgrade has put it in place, on the user's terminal. A target version
// without the command (a pinned older release) is skipped. A var so
// tests don't run a binary.
var postUpgradeIndexBuild = func(bin string) {
	// An unknown subcommand prints its parent's help and exits 0, so the
	// probe reads the usage line.
	out, err := exec.Command(bin, "admin", "index-build", "--help").Output()
	if err != nil || !strings.Contains(string(out), "admin index-build [flags]") {
		return
	}
	c := exec.Command(bin, "admin", "index-build", "--quiet")
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl-C reaches the child too, which stops the build (or, before
	// it starts, exits); this process must outlive it to finish the
	// upgrade's remaining steps. A caught signal, unlike an ignored one,
	// is not passed on to the child.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	if err := c.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "The index build didn't finish (%v). To run it later: %s\n", err, indexBuildCmd)
	}
}
