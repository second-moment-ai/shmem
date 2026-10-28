package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharestatus"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// The read/plumbing subcommands of `shmem share`: status (also the bare
// verb), scan, log, rules, discard.

// renderShareStatus is bare `shmem share`: a pure READ of the sharing
// setup. One block per space you share into — who can read it, the
// rules aimed at it, what never goes there, how much has been shared —
// then the nominations awaiting review. Nothing is generated here;
// `shmem share scan` (or the session-end hook) creates nominations, and
// the history itself is `shmem share log`.
func renderShareStatus(asJSON bool) error {
	sum, err := sharestatus.Load()
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(os.Stdout).Encode(sum)
	}
	// A nomination keeps the target aimed at scan time, so a rule fix
	// does not heal it — an unknown aim is marked here, before a share
	// is attempted. Checked only when a foreign target is actually
	// pending (zero network calls otherwise).
	resolver := sharing.NewTargetResolver()
	unknown := func(target string) bool {
		return resolver.Check(target).Status == sharing.TargetUnknown
	}
	printShareStatus(os.Stdout, sum, time.Now(), unknown)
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
			if it.DistilledID != "" {
				label = "distilled"
			}
			detail := fmt.Sprintf("(%s · %d facts", it.ID, len(it.SourceIDs))
			if it.Rule != "" {
				detail += " · rule: " + truncateMiddle(it.Rule, 24)
			}
			if it.Target != "" && unknownTarget != nil && unknownTarget(it.Target) {
				detail += " · unknown target " + it.Target + " — re-aim with --to"
			}
			detail += ")"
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
				target := it.Target
				if target == "" && len(sum.Spaces) > 0 {
					target = sum.Spaces[0].Target // the default target sorts first
				}
				aim = "→ " + target
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", label, truncateMiddle(it.Title, 46), aim, detail)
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
			return renderShareStatus(asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

// newShareScanCmd implements `shmem share scan` — the one nomination
// verb: evaluate new facts against the rules (respecting never-rules)
// and nominate spans or distilled facts (share-mode rules share
// immediately, loudly).
func newShareScanCmd() *cobra.Command {
	var since string
	var project string
	var quiet bool
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Evaluate new facts against your share rules, nominating (or auto-sharing)",
		RunE: func(cmd *cobra.Command, args []string) error {
			root := projects.GetShmemRoot()
			var sinceT time.Time
			if since != "" {
				t, err := parseTimeArg(since)
				if err != nil {
					return fmt.Errorf("invalid --since: %w", err)
				}
				sinceT = t
			}
			res, err := staging.Scan(root, projects.GetActiveDBPath(), getQALLM(getLLM()),
				sinceT, project, getCallerUser(), caller.Agent())
			if err != nil {
				if quiet {
					return nil // hook-spawned: never noisy, never fatal
				}
				return err
			}
			if quiet {
				return nil
			}
			printScanResult(res)
			return nil
		},
	}
	cmd.Flags().StringVar(&since, "since", "", "Evaluate facts after this time (default: since last scan, or 24h)")
	cmd.Flags().StringVar(&project, "project", "", "Only facts from this project")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "No output (hook mode)")
	return cmd
}

func printScanResult(res staging.ScanResult) {
	if res.Empty() {
		fmt.Printf("Scanned %d facts: nothing new to share.\n", res.Evaluated)
		printScanWarnings(res)
		return
	}
	fmt.Printf("Scanned %d facts:\n", res.Evaluated)
	for _, n := range res.Nominations {
		kind := "span"
		if n.Distilled {
			kind = "distilled"
		}
		detail := fmt.Sprintf("%s · %s of %d fact(s) · rule: %s", n.ID, kind, n.Facts, n.Rule)
		if n.Target != "" {
			detail += " · → " + n.Target
		}
		fmt.Printf("  nominated:  %s  (%s)\n", truncateMiddle(n.Title, 44), detail)
	}
	for _, n := range res.Updated {
		fmt.Printf("  updated:    %s  (%s — new facts merged in)\n", truncateMiddle(n.Title, 44), n.ID)
	}
	for _, a := range res.AutoShared {
		fmt.Printf("  shared:     %s  → %s  (%s · rule: %s)\n", truncateMiddle(a.Title, 44), a.Target, a.ID, a.Rule)
	}
	for _, id := range res.Blocked {
		fmt.Printf("  blocked:    %s  (auto-share failed closed; see: shmem share)\n", id)
	}
	printScanWarnings(res)
	if len(res.Nominations)+len(res.Updated) > 0 {
		fmt.Println("Review with: shmem share")
	}
}

func printScanWarnings(res staging.ScanResult) {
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
		Short: "Drop a nomination (recorded privately; never re-nominated)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := staging.Discard(projects.GetShmemRoot(), args[0],
				getCallerUser(), caller.Agent()); err != nil {
				return err
			}
			fmt.Printf("Discarded %s\n", args[0])
			return nil
		},
	}
}

// newShareRulesCmd shows or edits share-rules.yml.
func newShareRulesCmd() *cobra.Command {
	var edit bool
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Show (or --edit) your share rules (share-rules.yml)",
		Long: `Shows the share-rules file (or opens it with --edit). The full spec:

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

With a remote configured, the rules live on the server, which runs
them; this command shows and edits that copy.

Sharing is off by default: set SHMEM_SHARING=on (in ~/.shmem/.env or
your shell) to enable it. Once on, the nomination scan runs after
working sessions and only proposes — nothing shares without an
explicit act or a share-mode rule. SHMEM_SCAN=off silences just the
ambient scan while leaving the explicit verbs working.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				if edit {
					return editRemoteShareRules(cmd.Context())
				}
				doc, err := remoteShareRules(cmd.Context())
				if err != nil {
					return err
				}
				mirrorRules(doc.Content)
				fmt.Printf("# share rules on the server (edit: shmem share rules --edit)\n\n%s", doc.Content)
				if cfg, err := staging.ParseRules([]byte(doc.Content)); err == nil {
					warnUnknownRuleTargets(cfg)
				}
				return nil
			}
			root := projects.GetShmemRoot()
			if err := staging.EnsureRulesFile(root); err != nil {
				return err
			}
			if edit {
				if err := openInEditor(staging.RulesPath(root)); err != nil {
					return err
				}
				// Rule-write time is the earliest a bad edit is knowable:
				// a parse error fails loudly, an unknown target warns —
				// not at share time, when the user is committed.
				cfg, err := staging.LoadRulesConfig(root)
				if err != nil {
					return err
				}
				warnUnknownRuleTargets(cfg)
				return nil
			}
			data, err := os.ReadFile(staging.RulesPath(root))
			if err != nil {
				return err
			}
			fmt.Printf("# %s\n\n%s", staging.RulesPath(root), string(data))
			if cfg, err := staging.LoadRulesConfig(root); err == nil {
				warnUnknownRuleTargets(cfg)
			}
			return nil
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
func warnUnknownRuleTargets(cfg staging.RulesConfig) {
	resolver := sharing.NewTargetResolver()
	seen := map[string]bool{}
	for _, rt := range cfg.Targets() {
		key := rt.Where + "\x00" + rt.Target
		if seen[key] {
			continue
		}
		seen[key] = true
		if chk := resolver.Check(rt.Target); chk.Status == sharing.TargetUnknown {
			fmt.Fprintf(os.Stderr, "warning: %s aims at %q, which the remote doesn't know — %s\n",
				rt.Where, rt.Target, chk.Hint())
		}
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
		Short: "History of shared facts (everything you can see; --all adds private judgments)",
		RunE: func(cmd *cobra.Command, args []string) error {
			var sinceT time.Time
			if since != "" {
				t, err := parseTimeArg(since)
				if err != nil {
					return fmt.Errorf("invalid --since: %w", err)
				}
				sinceT = t
			}
			return renderShareLog(project, sinceT, all, asJSON)
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Only events from this shared project")
	cmd.Flags().StringVar(&since, "since", "", "Only events after this time (relative like 7d, 48h, 2w, or a date)")
	cmd.Flags().BoolVar(&all, "all", false, "Include private judgments (discards) that never leave this machine")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output JSON")
	return cmd
}

func renderShareLog(project string, since time.Time, all, asJSON bool) error {
	rows, err := sharing.NewPublisher().ShareLog(project, since, all)
	if err != nil {
		return err
	}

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
	fmt.Fprintln(w, "WHEN\tACTOR\tEVENT\tFACT\tN\tTARGET\tSNIPPET")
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
			factCol, r.Count, r.Target, truncateMiddle(r.Snippet, 40))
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

// truncateMiddle shortens s to max runes keeping both ends visible.
func truncateMiddle(s string, max int) string {
	r := []rune(s)
	if len(r) <= max || max < 5 {
		return s
	}
	half := (max - 1) / 2
	return string(r[:half]) + "…" + string(r[len(r)-(max-1-half):])
}
