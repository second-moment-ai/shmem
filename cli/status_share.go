package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/sharestatus"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// The read/plumbing subcommands of `shmem share`: status (also the bare
// verb), scan, log, rules, discard, forget.

// renderShareStatus is bare `shmem share`: a pure READ of the sharing
// setup. One block per space you share into — who can read it, the
// rules aimed at it, what never goes there, how much has been shared —
// then the nominations awaiting review. Nothing is generated here;
// `shmem share scan` (or the session-end hook) creates nominations, and
// the history itself is `shmem share log`.
func renderShareStatus(ctx context.Context, asJSON bool) error {
	out, err := shareCallTool(ctx, "share_status", nil)
	if err != nil {
		return shareErr(err)
	}
	if asJSON {
		fmt.Println(out)
		return nil
	}
	var view struct {
		sharestatus.Summary
		// A nomination keeps the target aimed at scan time, so a rule
		// fix does not heal it; the server names the unknown aims.
		TargetWarnings []string `json:"target_warnings"`
		SharingOff     bool     `json:"sharing_off"`
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return fmt.Errorf("unrecognized share_status response: %w", err)
	}
	// A server from before replays nominated only sends no auto_share,
	// and shares what a share-mode rule matches: absent is not false.
	var sent struct {
		Replay *struct {
			AutoShare *bool `json:"auto_share"`
		} `json:"replay"`
	}
	if json.Unmarshal([]byte(out), &sent) == nil && sent.Replay != nil && sent.Replay.AutoShare == nil {
		view.Summary.ReplayModeUnknown = true
	}
	if view.SharingOff {
		fmt.Println("Sharing is off for your account: nothing new is nominated or shared. Turn it on with: shmem share enable")
		fmt.Println()
	}
	printShareStatus(os.Stdout, view.Summary, time.Now(), nil)
	for _, w := range view.TargetWarnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	return nil
}

// printShareStatus renders the summary as text.
// unknownTarget reports whether a nomination's aim is a target the
// remote doesn't know.
func printShareStatus(out io.Writer, sum sharestatus.Summary, now time.Time, unknownTarget func(string) bool) {
	for i, sp := range sum.Spaces {
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "Sharing with %s (%s)\n", sp.Target, readersLabel(sp))
		w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		for _, r := range sp.Rules {
			mode := "review"
			if r.Mode == staging.ModeShare {
				mode = "auto"
			}
			switch {
			case r.Title == "":
				fmt.Fprintf(w, "  %-6s  everything nominated from project %s\n", mode, r.Project)
			case r.Project != "":
				fmt.Fprintf(w, "  %-6s  %s (project %s)\t%s\n", mode, r.Title, r.Project, oneLine(r.Criteria, 56))
			default:
				fmt.Fprintf(w, "  %-6s  %s\t%s\n", mode, r.Title, oneLine(r.Criteria, 56))
			}
		}
		if len(sp.Never) > 0 {
			fmt.Fprintf(w, "  %-6s  %s\n", "never", strings.Join(sp.Never, " · "))
		}
		w.Flush()
		fmt.Fprintf(out, "  %s\n", sharedLine(sp, sum.Window, now))
	}

	fmt.Fprintln(out)
	if len(sum.Nominations) == 0 {
		fmt.Fprintln(out, "Nothing awaiting review.")
	} else {
		multi := len(sum.Spaces) > 1
		fmt.Fprintf(out, "Awaiting review (%d):\n", len(sum.Nominations))
		w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		for _, it := range sum.Nominations {
			label := "span"
			switch {
			case it.DistilledID != "":
				// An older nomination's one minted fact, redacted or
				// narrated: which isn't recorded.
				label = "distilled"
			case it.Form == staging.FormNarrate:
				label = "narrated"
			case len(it.ShipIDs) > 0:
				label = "redacted"
			}
			count := fmt.Sprintf("%d facts", len(it.SourceIDs))
			if it.Form == staging.FormNarrate && it.DistilledID == "" {
				// As scan and share show count it.
				count = narratedKind(len(it.SourceIDs), len(it.Shipping()))
			}
			if it.Redacted() {
				count += staging.RedactedShips(len(it.SourceIDs), len(it.Shipping()))
			}
			detail := fmt.Sprintf("(%s · %s", it.ID, count)
			if it.Rule != "" {
				detail += " · rule: " + truncateMiddle(it.Rule, 24)
			}
			if aim := it.Aim(); aim != "" && unknownTarget != nil && unknownTarget(aim) {
				detail += " · unknown target " + aim + " — re-aim with --to"
			}
			if it.TargetOverride != "" {
				own := it.Target
				if own == "" {
					own = "the default target"
				}
				detail += " · aimed here instead of " + own
			}
			detail += ")"
			if it.NarratedWhy != "" && it.Narrated() {
				detail += " — narrated: " + it.NarratedWhy
			}
			if it.Note != "" {
				// Only a failed auto-share is BLOCKED; other notes (e.g.
				// a dropped aim) annotate a normal pending nomination.
				if strings.HasPrefix(it.Note, "auto-share blocked") {
					label = "blocked"
				}
				detail += " — " + it.Note
			}
			aim := ""
			if multi {
				target := it.Aim()
				if target == "" && len(sum.Spaces) > 0 {
					target = sum.Spaces[0].Target // the default target sorts first
				}
				aim = "→ " + target
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", label, truncateTitle(it.Title, 46), aim, detail)
		}
		w.Flush()
		fmt.Fprintln(out, "  (preview: shmem share show <n-id> · share: shmem share <n-id> · drop: shmem share discard <n-id>)")
	}

	fmt.Fprintln(out)
	footer := "History: shmem share log --since " + sum.Window
	if !sum.LastScan.IsZero() {
		footer += " · last scan " + sum.LastScan.Local().Format("15:04")
	}
	fmt.Fprintln(out, footer)
	if r := sum.Replay; r != nil {
		fmt.Fprintln(out, replayLine(*r, sum.ReplayModeUnknown))
	}
	if sum.Unreadable > 0 {
		fmt.Fprintf(out, "Skipped %d facts: the scan model's answer for them could not be read (latest %s).\n",
			sum.Unreadable, sum.UnreadableAt.Local().Format("Jan 2 15:04"))
		if sum.ScansStopped {
			fmt.Fprintln(out, "Scans have stopped rather than skip more, so new facts wait until the scan model answers in the expected format.")
		}
	}
}

// readersLabel names who can read a space: you first, then everyone
// else. An incomplete roster (the server didn't answer) lists who it
// could and says so, rather than implying nobody else can read it.
func readersLabel(sp sharestatus.Space) string {
	var names []string
	for _, p := range sp.People {
		if sp.RosterComplete && !p.Reader {
			continue // shared here once, but can no longer read it
		}
		names = append(names, personName(p))
	}
	switch {
	case !sp.RosterComplete:
		return strings.Join(names, ", ") + "; couldn't reach the server for everyone with access"
	case len(names) <= 1:
		return "only you: no one has access yet"
	}
	return strings.Join(names, ", ")
}

func personName(p sharestatus.Person) string {
	if p.You {
		return "you"
	}
	return p.ID
}

// sharedLine summarizes a space's share history: the standing total,
// who shared it, and how much landed inside the status window.
func sharedLine(sp sharestatus.Space, window string, now time.Time) string {
	if sp.Shared == 0 {
		return "Nothing shared yet."
	}
	since := sp.First.Local().Format("Jan 2")
	if sp.First.Year() != now.Year() {
		since = sp.First.Local().Format("Jan 2, 2006")
	}
	line := fmt.Sprintf("%d shared since %s", sp.Shared, since)

	var by []string
	for _, p := range sp.People {
		if p.Shared > 0 {
			by = append(by, fmt.Sprintf("%d by %s", p.Shared, personName(p)))
		}
	}
	if len(by) == 1 && sp.People[0].You && sp.People[0].Shared == sp.Shared {
		by = []string{"all by you"}
	}
	if len(by) > 0 {
		line += " · " + strings.Join(by, ", ")
	}

	if sp.Recent == 0 {
		line += " · none in the last " + window
	} else {
		line += fmt.Sprintf(" · %d in the last %s", sp.Recent, window)
	}
	return line
}

// oneLine collapses a rule's (often multi-line YAML) criteria to one
// line, truncated.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

func newShareStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Who you share with, the rules aimed at each space, and nominations awaiting review (same as bare 'shmem share')",
		RunE: func(cmd *cobra.Command, args []string) error {
			return renderShareStatus(cmd.Context(), asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// newShareScanCmd implements `shmem share scan` — the one nomination
// verb: the server evaluates your new facts against your rules
// (respecting never-rules) and nominates spans or distilled facts
// (share-mode rules share immediately, loudly). The server also runs it
// on its own after your writes arrive.
func newShareScanCmd() *cobra.Command {
	var quiet, autoShare bool
	var since string
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Evaluate new facts against your share rules now, nominating (or auto-sharing)",
		Long: `Evaluate new facts against your share rules now, nominating (or
auto-sharing) what they cover. The server also scans on its own after
your writes arrive.

With --since, replay older memory instead: history from before you
turned sharing on, or from before a rule change. The server works
through it in the background, a window at a time, under your current
rules; anything already shared, nominated or discarded is skipped.
"shmem share" shows how far it has got. To have nominations proposed
afresh under changed rules, clear them first: shmem share forget --all

A replay only nominates: what a rule in "mode: share" matches is staged
for you to review, like a draft rule's, because a history is read far
faster than you can check what it places. Add --auto-share to let those
rules share what the replay finds without review, as they do for new
facts.`,
		Example: `  shmem share scan
  shmem share scan --since 2026-03-01   # replay memory from March 1, nominating
  shmem share scan --since all          # replay all of it, nominating
  shmem share scan --since all --auto-share   # ...and let share-mode rules share`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if autoShare && since == "" {
				return fmt.Errorf("--auto-share applies to a replay: use it with --since. A scan of new facts already shares what share-mode rules match")
			}
			if since != "" {
				// Parsed here, so a bad value fails before the call.
				arg := "all"
				if since != "all" {
					t, err := parseTimeArg(since)
					if err != nil {
						return err
					}
					arg = t.UTC().Format(time.RFC3339)
				}
				// The outer auto_share shadows the state's own: absent
				// from a server that predates nominate-only replays.
				var r struct {
					staging.ReplayState
					Mode *bool `json:"auto_share"`
				}
				toolArgs := map[string]any{"since": arg}
				if autoShare {
					toolArgs["auto_share"] = true
				}
				out, err := shareTool(cmd.Context(), "scan_shares", toolArgs, &r)
				if err != nil {
					return shareErr(err)
				}
				if quiet {
					return nil
				}
				if r.Until.IsZero() {
					fmt.Println(out) // an older server's own word
					return nil
				}
				start := "your earliest memory"
				if !r.From.IsZero() {
					start = r.From.Local().Format("Jan 2, 2006 15:04")
				}
				fmt.Printf("Replaying memory from %s up to %s under your current share rules.\n"+
					"%s\n"+
					"The server works through it in the background; \"shmem share\" shows how far it has got.\n",
					start, r.Until.Local().Format("Jan 2 15:04"), replayModeNote(r.Mode))
				return nil
			}
			out, err := shareCallTool(cmd.Context(), "scan_shares", nil)
			if err != nil {
				if quiet {
					return nil
				}
				return shareErr(err)
			}
			if quiet {
				return nil
			}
			var res staging.ScanResult
			if json.Unmarshal([]byte(out), &res) != nil {
				fmt.Println(out) // the server's own word: a scan already running, or too soon
				return nil
			}
			printScanResult(res)
			return nil
		},
	}
	cmd.Flags().BoolVar(&quiet, "quiet", false, "No output")
	cmd.Flags().StringVar(&since, "since", "", `Replay memory from this time, or "all"; nominates only. Time: `+timeArgHelp)
	cmd.Flags().BoolVar(&autoShare, "auto-share", false, `With --since: let "mode: share" rules share what the replay finds without review`)
	return cmd
}

func printScanResult(res staging.ScanResult) {
	if res.Empty() {
		fmt.Printf("Scanned %d facts: nothing new to share.\n", res.Evaluated)
		printScanNotes(res)
		return
	}
	fmt.Printf("Scanned %d facts:\n", res.Evaluated)
	for _, n := range res.Nominations {
		kind := staging.KindOf(n.Facts, n.Distilled, n.Redacted, n.Ships)
		detail := fmt.Sprintf("%s · %s · rule: %s", n.ID, kind, n.Rule)
		if n.Target != "" {
			detail += " · → " + n.Target
		}
		if n.Narrated != "" {
			detail += " · narrated: " + n.Narrated
		}
		fmt.Printf("  nominated:  %s  (%s)\n", truncateTitle(n.Title, 44), detail)
	}
	for _, n := range res.Updated {
		fmt.Printf("  updated:    %s  (%s — new facts merged in)\n", truncateTitle(n.Title, 44), n.ID)
	}
	for _, a := range res.AutoShared {
		detail := fmt.Sprintf("%s · rule: %s", a.ID, a.Rule)
		if a.Narrated != "" {
			detail += " · narrated: " + a.Narrated
		}
		fmt.Printf("  shared:     %s  → %s  (%s)\n", truncateTitle(a.Title, 44), a.Target, detail)
	}
	for _, id := range res.Blocked {
		fmt.Printf("  held:       %s  (not auto-shared; the note says why — see: shmem share)\n", id)
	}
	printScanNotes(res)
	if len(res.Nominations)+len(res.Updated) > 0 {
		fmt.Println("Review with: shmem share")
	}
}

func printScanNotes(res staging.ScanResult) {
	if res.More {
		fmt.Println("More facts are waiting past this scan; the next one takes them up.")
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "  warning:    %s\n", w)
	}
}

// newShareDiscardCmd implements `shmem share discard` — drop a
// nomination. Recorded privately; the same facts are never
// re-nominated.
func newShareDiscardCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "discard <n-id>",
		Short: "Turn a nomination down for good (recorded privately; never re-nominated)",
		Long: `Turn a nomination down. The decision is recorded privately, and the
same facts are never nominated again.

To clear a nomination without that lasting no, so a later scan may
propose it again (after changing your rules, say), use: shmem share forget`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := shareCallTool(cmd.Context(), "discard_nomination", map[string]any{"nomination_id": args[0]}); err != nil {
				return shareErr(err)
			}
			fmt.Printf("Discarded %s\n", args[0])
			return nil
		},
	}
}

// forgetResult is forget_nomination's structured result, as the CLI
// reads it.
type forgetResult struct {
	Forgotten []struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Status string `json:"status"`
	} `json:"forgotten"`
	MintedDeleted int    `json:"minted_deleted"`
	MintedKept    int    `json:"minted_kept"`
	Warning       string `json:"warning"`
}

// newShareForgetCmd implements `shmem share forget` — clear
// nominations without recording a decision, so they may be nominated
// again.
func newShareForgetCmd() *cobra.Command {
	var all, discarded, yes bool
	cmd := &cobra.Command{
		Use:   "forget <n-id>... | --all",
		Short: "Clear nominations without deciding on them (they may be nominated again)",
		Long: `Remove nominations from your review list as if they had never been
proposed. Unlike discard, which records a no so the same facts are never
nominated again, forget keeps nothing: a later scan that reads those
facts may nominate them again, under your rules as they are then.

Use it to start over after changing your rules, or to undo a discard
(name the discarded nomination, or use --all --discarded).

Forget shares and unshares nothing, and a nomination you already shared
can't be forgotten. Your own facts stay in memory. The redacted or
narrated copies a scan wrote for a forgotten nomination are deleted with
it, unless something shared still uses them.

A scan reads only facts that arrived since the last one, so to have
forgotten moments proposed again, replay your history:

  shmem share scan --since 2026-01-01`,
		Example: `  shmem share forget n-1a2b3c4d
  shmem share forget --all
  shmem share forget --all --discarded --yes`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !all && len(args) == 0 {
				return errors.New("name the nominations to forget, or pass --all")
			}
			if all && len(args) > 0 {
				return errors.New("pass nomination ids or --all, not both")
			}
			if discarded && !all {
				return errors.New("--discarded goes with --all; to forget one discarded nomination, name it")
			}
			ctx := cmd.Context()
			req := map[string]any{"nomination_ids": args, "all": all, "include_discarded": discarded}
			if !yes {
				req["dry_run"] = true
				var plan forgetResult
				if _, err := shareTool(ctx, "forget_nomination", req, &plan); err != nil {
					return shareErr(err)
				}
				if len(plan.Forgotten) == 0 {
					fmt.Println("No nominations to forget.")
					return nil
				}
				staged := 0
				for _, f := range plan.Forgotten {
					if f.Status != staging.StatusDiscarded {
						staged++
					}
				}
				what := fmt.Sprintf("%d nomination(s) awaiting review", staged)
				if n := len(plan.Forgotten) - staged; n > 0 && staged > 0 {
					what += fmt.Sprintf(" and %d discarded", n)
				} else if n > 0 {
					what = fmt.Sprintf("%d discarded nomination(s)", n)
				}
				if !confirm(fmt.Sprintf("Forget %s? Nothing is shared or unshared, and a later scan may nominate them again.", what)) {
					fmt.Println("Aborted.")
					return nil
				}
				// Forget what was confirmed, by id: a nomination a scan
				// adds while the question waits is not part of the yes.
				ids := make([]string, 0, len(plan.Forgotten))
				for _, f := range plan.Forgotten {
					ids = append(ids, f.ID)
				}
				req = map[string]any{"nomination_ids": ids}
			}
			var res forgetResult
			if _, err := shareTool(ctx, "forget_nomination", req, &res); err != nil {
				return shareErr(err)
			}
			if len(res.Forgotten) == 0 {
				fmt.Println("No nominations to forget.")
				return nil
			}
			fmt.Printf("Forgot %d nomination(s).\n", len(res.Forgotten))
			if res.MintedDeleted > 0 {
				fmt.Printf("Deleted %d redacted or narrated fact(s) written for them.\n", res.MintedDeleted)
			}
			if res.MintedKept > 0 {
				fmt.Printf("Kept %d such fact(s) that something shared or another nomination still uses.\n", res.MintedKept)
			}
			if res.Warning != "" {
				fmt.Fprintf(os.Stderr, "warning: %s\n", res.Warning)
			}
			fmt.Println("To have them proposed again under your current rules: shmem share scan --since <date>")
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Forget every nomination awaiting review")
	cmd.Flags().BoolVar(&discarded, "discarded", false, "With --all, also forget discarded nominations, so they may be nominated again")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Don't ask for confirmation")
	return cmd
}

// newShareRulesCmd shows or edits share-rules.yml.
func newShareRulesCmd() *cobra.Command {
	var edit bool
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Show (or --edit) your share rules (share-rules.yml)",
		Long: `Shows your share rules (or opens them with --edit). They live on your
shmem server, which runs them. The full spec:

  settings:
    status-window: 7d              # the window status counts recent shares in
    default-target: team-memories  # target when no --to / target: is given

  rules:                           # evaluated against new facts on scan
    - title: milestones            # unique name; nominations cite it
      criteria: <natural language> # what the rule matches
      mode: draft                  # draft = nominate for review (default)
                                   # share = share immediately, loudly
      target: perf-notes           # optional; pre-aims nominations, and
                                   # is where share-mode rules share to

  never:                           # what must NOT be shared (global)
    - title: credentials
      criteria: secrets, tokens, API keys, passwords

  projects:                        # per-project configuration
    - project: my-project
      mode: share                  # auto-share nominations from it
      target: team-memories
      rules: [...]                 # evaluated only for this project
      never: [...]                 # TARGET-scoped: applies to everything
                                   # shared INTO this project, merged
                                   # with the global never rules

Resolution order: the matched rule's own mode/target beats the project
default, which beats the global default; an explicit --to beats all.
An explicit "mode: draft" pins review even under a project share
default. Never rules guide the scan and ride into distillations as
strict omissions; a manual single-fact share bypasses them (a
deliberate act) — deterministic .shmemignore filters still apply,
fail-closed, at the boundary.

Sharing is off until you turn it on for your account: shmem share
enable. Once on, the server scans your facts after you work and only
proposes — nothing shares without an explicit act or a share-mode rule.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return shareErr(showOrEditRemoteRules(cmd.Context(), edit))
		},
	}
	cmd.Flags().BoolVar(&edit, "edit", false, "Open the rules file in your editor")
	return cmd
}

// warnUnknownRuleTargets checks every target the rules file aims at
// against the remote's shared-project listing and warns on the ones the
// remote doesn't know — each is a rule whose nominations would be dead
// on arrival. Unverifiable (no remote, unreachable) stays silent: the
// server is the authority, and a network blip must not cry wolf.
func warnUnknownRuleTargets(ctx context.Context, cfg staging.RulesConfig) {
	resolver := sharing.NewTargetResolverFunc(func() ([]string, bool) { return reachableRefs(ctx) })
	for _, w := range unknownRuleTargets(cfg, resolver, sharing.Publisher{}.OwnTarget) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	for _, w := range cfg.Warnings() {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
}

// newShareLogCmd implements `shmem share log` — ONE history of shared
// facts across everything you can see: share-events from every space
// held locally (yours and swept foreign ones), target always shown.
// --all adds private judgments (discards) from the local ledger — those
// never replicate.
func newShareLogCmd() *cobra.Command {
	var project string
	var since string
	var all bool
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "log",
		Short: "History of shared facts (your spaces; --all adds private judgments)",
		RunE: func(cmd *cobra.Command, args []string) error {
			var t time.Time
			if since != "" {
				var err error
				if t, err = parseTimeArg(since); err != nil {
					return fmt.Errorf("invalid --since: %w", err)
				}
			}
			return renderShareLog(cmd.Context(), project, t, all, asJSON)
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Only events from this shared project")
	cmd.Flags().StringVar(&since, "since", "", "Only events after this time: "+timeArgHelp)
	cmd.Flags().BoolVar(&all, "all", false, "Include private judgments (discards and forgets), which no one else sees")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func renderShareLog(ctx context.Context, project string, since time.Time, all, asJSON bool) error {
	args := map[string]any{}
	if project != "" {
		args["project"] = project
	}
	if !since.IsZero() {
		// Parsed here, in the user's zone, and sent as an exact UTC
		// instant, which every server version reads the same way.
		args["since"] = since.UTC().Format(time.RFC3339)
	}
	if all {
		args["include_private"] = true
	}
	out, err := shareCallTool(ctx, "share_log", args)
	if err != nil {
		return shareErr(err)
	}
	var got struct {
		Log []sharing.LogEntry `json:"log"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		return fmt.Errorf("unrecognized share_log response: %w", err)
	}
	rows := got.Log
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(rows)
	}
	if len(rows) == 0 {
		if !since.IsZero() {
			fmt.Printf("Nothing shared since %s. See: shmem share log\n", since.Local().Format("2006-01-02 15:04"))
			return nil
		}
		fmt.Println("No shared history yet. See: shmem share")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "WHEN\tACTOR\tEVENT\tFACT\tN\tTARGET\tTITLE")
	spanned := false
	for _, r := range rows {
		note := ""
		if r.Private {
			note = " (private)"
		}
		// The FACT column is the FULL span-head id — copyable straight
		// into `shmem unshare` (any member retracts the whole span). A
		// span of >1 is marked * ; `shmem share show <id>` lists it.
		factCol := r.FactID
		if len(r.FactIDs) > 1 {
			factCol += "*"
			spanned = true
		}
		fmt.Fprintf(w, "%s\t%s\t%s%s\t%s\t%s\t%s\t%s\n",
			r.When.Local().Format("2006-01-02 15:04"), r.Actor, r.Event, note,
			factCol, r.Count, r.Target, truncateTitle(r.Heading(), 40))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if spanned {
		fmt.Println("\n  * a span share — the id shown retracts the whole span; " +
			"`shmem share show <id>` lists its members.")
	}
	return nil
}

// truncateTitle shortens a title to at most max runes, ending with "…".
// It cuts at a word boundary when one is near, and drops a bracket the
// cut left open, so no half word or stray "(" shows.
func truncateTitle(s string, max int) string {
	r := []rune(s)
	if len(r) <= max || max < 5 {
		return s
	}
	cut := r[:max-1]
	if i := lastIndexRune(cut, ' '); i >= max/2 {
		cut = cut[:i]
	}
	cut = dropOpenBracket(cut)
	return strings.TrimRight(string(cut), " ,;:-–—") + "…"
}

// dropOpenBracket cuts r before the first bracket it leaves unclosed,
// unless that would leave almost nothing.
func dropOpenBracket(r []rune) []rune {
	pairs := map[rune]rune{')': '(', ']': '[', '}': '{'}
	var open []int
	for i, c := range r {
		switch c {
		case '(', '[', '{':
			open = append(open, i)
		case ')', ']', '}':
			if n := len(open); n > 0 && r[open[n-1]] == pairs[c] {
				open = open[:n-1]
			}
		}
	}
	if len(open) == 0 || open[0] < len(r)/3 {
		return r
	}
	return r[:open[0]]
}

func lastIndexRune(r []rune, c rune) int {
	for i := len(r) - 1; i >= 0; i-- {
		if r[i] == c {
			return i
		}
	}
	return -1
}

// truncateMiddle shortens s to max runes keeping both ends visible.
func truncateMiddle(s string, max int) string {
	r := []rune(s)
	if len(r) <= max || max < 5 {
		return s
	}
	half := (max - 1) / 2
	return string(r[:half]) + "…" + string(r[len(r)-(max-1-half):])
}

// replayLine says how far a history replay has got, and whether it
// shares what share-mode rules match or only nominates it. unknown is
// a server that didn't say: one from before replays nominated only,
// which shares them.
func replayLine(r staging.ReplayState, unknown bool) string {
	mode := "nominating only"
	switch {
	case unknown:
		mode = "this server predates nominate-only replays: sharing under share-mode rules without review"
	case r.AutoShare:
		mode = "auto-sharing under share-mode rules"
	}
	facts, total, _ := r.Progress()
	if total == 0 {
		return fmt.Sprintf("Replaying history under your current rules (%s): starting.", mode)
	}
	return fmt.Sprintf("Replaying history under your current rules (%s): %d of %d facts read (%d%%), up to %s.",
		mode, facts, total, 100*facts/total, r.Until.Local().Format("Jan 2 15:04"))
}

// replayModeNote is the line a replay's start prints about what it
// does with a share-mode rule's matches, from the server's answer. A
// server from before replays nominated only says nothing (nil): it
// shares them whatever was asked, and the note says so.
func replayModeNote(autoShare *bool) string {
	switch {
	case autoShare == nil:
		return "This server predates nominate-only replays: what a \"mode: share\" rule matches is shared without review."
	case *autoShare:
		return "Auto-share is on: what a \"mode: share\" rule matches is shared without review."
	}
	return "It only nominates: what a \"mode: share\" rule matches is staged for your review, not shared. Add --auto-share to share it without review."
}

// unknownRuleTargets returns one message per rules-file target the
// resolver doesn't know. own reads a target that names the caller's own
// account as its owner as the bare project (sharing.OwnTarget): that
// project is never in the listing of other accounts' projects, and it
// needs none to be known. The message keeps the target as written.
func unknownRuleTargets(cfg staging.RulesConfig, resolver *sharing.TargetResolver, own func(string) string) []string {
	var out []string
	seen := map[string]bool{}
	for _, rt := range cfg.Targets() {
		key := rt.Where + "\x00" + rt.Target
		if seen[key] {
			continue
		}
		seen[key] = true
		if chk := resolver.Check(own(rt.Target)); chk.Status == sharing.TargetUnknown {
			out = append(out, fmt.Sprintf("%s aims at %q, which the remote doesn't know — %s",
				rt.Where, rt.Target, chk.Hint()))
		}
	}
	return out
}
