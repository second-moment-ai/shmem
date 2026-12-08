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

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
)

// The upgrade window: a store written before the ranking index or session
// tracking existed has a one-time build to do (see store.BuildRankIndex).
// `shmem admin index-build` estimates it and, when it is short, runs it at
// once; when it is long it asks whether to run it now or later, and later
// marks the build deferred, so no background process works through the
// old facts meanwhile, and the agents' hooks remind the user once a day.
// install and upgrade run it once the new binary is in place. A user who
// answers never is not asked or reminded again. On macOS and Linux a
// deferred build is also scheduled to start on its own at night (see
// index_build_schedule.go).

// indexBuildNowLimit is the longest estimate that is built without
// asking: five minutes, with room for the estimate to be 10% short.
// Without a terminal, where nobody chose to wait, only an estimate under
// indexBuildUnattendedLimit is built.
const (
	indexBuildNowLimit        = 5*time.Minute + 30*time.Second
	indexBuildUnattendedLimit = time.Minute
)

// indexBuildCmd is how the user runs the build; printed in hints.
const indexBuildCmd = "shmem admin index-build"

func newIndexBuildCmd() *cobra.Command {
	var yes, quiet, never, scheduled bool
	cmd := &cobra.Command{
		Use:   "index-build",
		Short: "Run the one-time index build an upgrade leaves for an existing store",
		Long: `Builds, for facts stored before this version, the indexes newer versions
keep as facts arrive: session tracking (which facts belong to which agent
session) and the ranking index (each fact's identifiers and word counts,
which ask's reranker and identifier links read). shmem install and shmem
upgrade run it for you.

It first prints an estimate, about 2 to 3 minutes per million facts. An
estimate of 5 minutes or less builds at once; a longer one asks whether
to build now, later (late at night is a good time), or never. Without a
terminal it never asks: a build estimated at a minute or more is left
for later and the command to run it is printed. Until a deferred build
runs, ask ranks with what is indexed so far, new facts are indexed as
they arrive, and your agents remind you once a day. On macOS and Linux a
deferred build also runs on its own at 3:00 at night, if the machine is
awake (or when it next wakes between 1:00 and 6:00).

--never turns the offer off for good: no reminders, no scheduled run,
and install and upgrade don't offer the build again. Running this command without it
still builds. With SHMEM_QA_RERANK and SHMEM_QA_IDENT_LINKS both off,
nothing reads the ranking index: shmem treats the build as turned off
the same way, and no background process indexes the old facts.

While it runs, agents' hooks may be slow to save memories, and a capture
can be dropped. Stopping it (Ctrl-C) keeps what it did; running it again
resumes.`,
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
	cmd.Flags().BoolVar(&yes, "yes", false, "Build now, however long the estimate")
	cmd.Flags().BoolVar(&never, "never", false, "Don't offer or remind of the build again")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "Run as install and upgrade do: quiet with nothing to build, and no offer once turned off")
	_ = cmd.Flags().MarkHidden("quiet")
	cmd.Flags().BoolVar(&scheduled, "scheduled", false, "Run as the scheduled job does: only at night, without asking")
	_ = cmd.Flags().MarkHidden("scheduled")
	cmd.MarkFlagsMutuallyExclusive("yes", "never")
	return cmd
}

type indexBuildOpts struct {
	yes      bool // build now whatever the estimate
	noPrompt bool // never ask (install --yes)
	// auto: run by install or upgrade, not asked for. It prints nothing
	// when there is nothing to build, and offers no build the user
	// turned off.
	auto   bool
	indent string
}

// indexBuildAction is what the command does with an estimate.
type indexBuildAction int

const (
	indexBuildNothing indexBuildAction = iota
	indexBuildNow
	indexBuildAsk
	indexBuildDefer
)

// decideIndexBuild picks the action for an estimate: nothing to build;
// build now when asked to, or when it is short (under 5 minutes on a
// terminal, under 1 without); otherwise ask, or, with nobody to ask,
// defer.
func decideIndexBuild(est store.UpgradeEstimate, yes, canAsk bool) indexBuildAction {
	switch {
	case est.Empty():
		return indexBuildNothing
	case yes:
		return indexBuildNow
	case canAsk && est.Total() <= indexBuildNowLimit:
		return indexBuildNow
	case !canAsk && est.Total() < indexBuildUnattendedLimit:
		return indexBuildNow
	case canAsk:
		return indexBuildAsk
	default:
		return indexBuildDefer
	}
}

// indexBuildAnswer is the answer to "build now?".
type indexBuildAnswer int

const (
	answerLater indexBuildAnswer = iota
	answerNow
	answerNever
)

// indexBuildCanAsk reports whether the build can ask on a terminal, and
// indexBuildConfirm asks whether to build now; vars so tests can answer.
var (
	indexBuildCanAsk  = isInteractive
	indexBuildConfirm = confirmIndexBuildNow
)

// indexBuildEstimate is store.FactStore.EstimateUpgrade; a var so tests
// can make a build long.
var indexBuildEstimate = (*store.FactStore).EstimateUpgrade

// indexBuildScheduler, when set, arranges for a deferred build to start
// on its own late at night, and returns a line telling the user when:
// scheduleIndexBuild on macOS (launchd) and Linux (systemd). Elsewhere it
// is nil, and a deferred build waits for the user, whom the hooks remind
// daily (indexBuildReminder).
var indexBuildScheduler func(dbPath string) (string, error)

// runIndexBuild estimates the store's build and builds, asks, or defers
// it (see decideIndexBuild).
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
	// Ctrl-C from here on stops the build, not the process: install runs
	// it in-process, and goes on with its other steps.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	est, err := indexBuildEstimate(st, false)
	if err != nil {
		return err
	}
	hadWork := !est.Empty()
	if hadWork && o.auto {
		// Turned off: one line, no estimate (it would write), no offer.
		if why := indexBuildOffReason(st); why != "" {
			// A job scheduled before it was turned off doesn't see the
			// shell's settings, and would still build: remove it.
			indexBuildUnschedule(dbPath)
			fmt.Fprintf(w, "%s%s Index build not offered (%s). To build later: %s\n", o.indent, markNote(), why, cyan(indexBuildCmd))
			return nil
		}
	}
	if hadWork {
		// Time one batch of each on this machine for the estimate; the
		// batches count as progress.
		if est.RankFacts >= store.RankBuildBatch {
			fmt.Fprintf(w, "%sTiming the one-time index build on this store...\n", o.indent)
		}
		if est, err = indexBuildEstimate(st, true); err != nil {
			return err
		}
		if ctx.Err() != nil && !est.Empty() {
			return deferIndexBuild(w, st, dbPath, o, "Stopped.")
		}
	}
	action := decideIndexBuild(est, o.yes, !o.noPrompt && indexBuildCanAsk())
	if action == indexBuildNothing {
		indexBuildUnschedule(dbPath)
		if _, deferred, _ := st.RankBuildDeferred(); deferred {
			_ = st.SetRankBuildDeferred(false)
		}
		if hadWork {
			// The timing batches built it all: as any build does, that
			// ends a never too.
			_ = st.SetRankBuildNever(false)
		}
		switch {
		case hadWork: // the timing batches were all there was
			fmt.Fprintf(w, "%s%s Index build done.\n", o.indent, markOK())
		case !o.auto:
			fmt.Fprintf(w, "%sIndexes are up to date; nothing to build.\n", o.indent)
		}
		return nil
	}
	fmt.Fprintf(w, "%s%s\n", o.indent, describeIndexBuild(est))
	switch action {
	case indexBuildAsk:
		answer := indexBuildConfirm(ctx, w, o.indent)
		switch answer {
		case answerNever:
			return neverIndexBuildOn(w, st, dbPath, o.indent)
		case answerLater:
			// A later answer wants reminders, even after an earlier never.
			if err := st.SetRankBuildNever(false); err != nil {
				return err
			}
			return deferIndexBuild(w, st, dbPath, o, "")
		}
	case indexBuildDefer:
		return deferIndexBuild(w, st, dbPath, o, "That is a minute or more, and there is no terminal to ask on, so it is left for later.")
	}
	return buildIndexNow(ctx, w, st, dbPath, o)
}

// indexBuildOffReason says why install and upgrade don't offer the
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

// neverIndexBuild is --never: the build is not offered or reminded of
// again.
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
	return neverIndexBuildOn(w, st, dbPath, "")
}

func neverIndexBuildOn(w io.Writer, st *store.FactStore, dbPath, indent string) error {
	if err := st.SetRankBuildNever(true); err != nil {
		return err
	}
	indexBuildUnschedule(dbPath)
	fmt.Fprintf(w, "%sThe index build won't be offered or reminded of again; ask ranks with what is indexed so far.\n", indent)
	fmt.Fprintf(w, "%sTo build it later: %s\n", indent, cyan(indexBuildCmd))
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
const hookWarning = "While it runs, agents' hooks may be slow to save memories, and a capture can be dropped."

// confirmIndexBuildNow asks whether to build now, later (the default),
// or never. Ctrl-C, or input ending, is later.
func confirmIndexBuildNow(ctx context.Context, w io.Writer, indent string) indexBuildAnswer {
	fmt.Fprintf(w, "%sThat is longer than 5 minutes, so you can run it later; late at night is a good time.\n", indent)
	fmt.Fprintf(w, "%s%s\n", indent, hookWarning)
	fmt.Fprintf(w, "%sBuild now? [y = now / N = later / never]: ", indent)
	select {
	case <-ctx.Done():
		fmt.Fprintln(w)
		return answerLater
	case line, ok := <-inputLines():
		if !ok {
			return answerLater
		}
		return parseIndexBuildAnswer(line)
	}
}

// parseIndexBuildAnswer reads an answer to "build now?": y or yes is now,
// never is never, anything else later.
func parseIndexBuildAnswer(line string) indexBuildAnswer {
	switch a := strings.ToLower(strings.TrimSpace(line)); {
	case a == "never":
		return answerNever
	case strings.HasPrefix(a, "y"):
		return answerNow
	default:
		return answerLater
	}
}

// deferIndexBuild marks the build deferred and says how to run it, after
// why, if given (a build deferred without asking).
func deferIndexBuild(w io.Writer, st *store.FactStore, dbPath string, o indexBuildOpts, why string) error {
	if err := st.SetRankBuildDeferred(true); err != nil {
		return err
	}
	markIndexBuildReminded(filepath.Join(dbPath, "facts"))
	in := o.indent
	if why != "" {
		fmt.Fprintf(w, "%s%s\n", in, why)
	}
	fmt.Fprintf(w, "%sUntil it runs, ask ranks with what is indexed so far; new facts are indexed as they arrive.\n", in)
	scheduled := false
	// Not when nothing reads the index: the job doesn't get the shell's
	// SHMEM_QA_* settings, so it would build it anyway.
	if indexBuildScheduler != nil && qa.RankingIndexUsed() {
		if when, err := indexBuildScheduler(dbPath); err == nil && when != "" {
			fmt.Fprintf(w, "%s%s\n", in, when)
			scheduled = true
		}
	}
	if !scheduled {
		fmt.Fprintf(w, "%sRun it when you can, ideally late at night:\n", in)
		fmt.Fprintf(w, "%s  %s\n", in, cyan(indexBuildCmd))
	}
	off := "turns that off"
	if scheduled {
		off = "turns both off"
	}
	fmt.Fprintf(w, "%s%s Your agents will remind you once a day until it has run (%s %s).\n", in, hookWarning, indexBuildCmd+" --never", off)
	return nil
}

// buildIndexNow runs the build with a progress line. Ctrl-C stops the
// build after its current batch, not the process, so install or upgrade
// goes on with its other steps; the build is then left deferred.
func buildIndexNow(ctx context.Context, w io.Writer, st *store.FactStore, dbPath string, o indexBuildOpts) error {
	fmt.Fprintf(w, "%sBuilding now. %s Ctrl-C stops it; running it again resumes.\n", o.indent, hookWarning)
	p := newBuildProgress(w, o.indent)
	start := time.Now()
	done, err := st.BuildRankIndex(ctx, p.report)
	p.finish()
	if err != nil {
		return fmt.Errorf("index build: %w (what it built is kept; run %s to resume)", err, indexBuildCmd)
	}
	if !done {
		fmt.Fprintf(w, "%sStopped before the end; what it built is kept.\n", o.indent)
		return deferIndexBuild(w, st, dbPath, o, "")
	}
	indexBuildUnschedule(dbPath)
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

// indexBuildRemindStamp is the file, in the store's facts directory,
// whose modification time is when the hooks last looked for a build to
// remind of.
const indexBuildRemindStamp = "index-build.reminded"

// indexBuildRemindEvery is how often the hooks remind of a build.
const indexBuildRemindEvery = 24 * time.Hour

func markIndexBuildReminded(factsDir string) {
	stamp := filepath.Join(factsDir, indexBuildRemindStamp)
	if err := os.WriteFile(stamp, nil, 0o600); err == nil {
		now := time.Now()
		_ = os.Chtimes(stamp, now, now)
	}
}

// indexBuildReminder returns, at most once per indexBuildRemindEvery, a
// note for the agent to pass on when the store's index build waits: it
// was deferred, or a backlog of at least one build batch is left (an
// upgrade by a binary that did not offer the build). On other prompts it
// costs a stat; once a day, a read-only look at the store.
func indexBuildReminder() string {
	factsDir := filepath.Join(projects.GetActiveDBPath(), "facts")
	if fi, err := os.Stat(filepath.Join(factsDir, indexBuildRemindStamp)); err == nil && time.Since(fi.ModTime()) < indexBuildRemindEvery {
		return ""
	}
	if _, err := os.Stat(filepath.Join(factsDir, "shmem.db")); err != nil {
		return ""
	}
	markIndexBuildReminded(factsDir)
	if !qa.RankingIndexUsed() {
		return ""
	}
	st, err := store.ReadUpgradeStatus(factsDir)
	if err != nil {
		return ""
	}
	return indexBuildNotice(st, projects.GetActiveDBPath())
}

// indexBuildNotice is the reminder for a store's state, "" when there is
// nothing to remind of. dbPath is the store's, to tell whether the
// scheduled job builds it.
func indexBuildNotice(st store.UpgradeStatus, dbPath string) string {
	if st.Never || st.Estimate.Empty() || (!st.Deferred && st.Estimate.RankFacts < store.RankBuildBatch) {
		return ""
	}
	run := fmt.Sprintf("To run it, in a terminal, ideally late at night: `%s`. ", indexBuildCmd)
	if indexBuildJobInstalled(dbPath) {
		run = fmt.Sprintf("It is scheduled to run on its own at %d:00 at night, if the machine is awake; to run it now, in a terminal: `%s`. ", indexBuildJobHour, indexBuildCmd)
	}
	return fmt.Sprintf("NOTICE for the user from shmem (tell them at a natural pause, in your own words): "+
		"shmem's one-time index build for this memory store has not run yet (%s facts, %s). "+
		"Until it runs, shmem's answers rank with a partial index. "+
		"%s"+
		"While it runs, hooks may be slow to save memories, and a capture can be dropped. "+
		"To stop these reminders: `%s --never`.",
		groupDigits(max(st.Estimate.RankFacts, st.Estimate.SessionFacts)), aboutDuration(st.Estimate.Total()), run, indexBuildCmd)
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
